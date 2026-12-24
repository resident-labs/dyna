package runtime

import (
	"context"
	"net/http"
	"sync"

	"github.com/resident-labs/dyna/contract"
	enginegit "github.com/resident-labs/dyna/engine/git"
	"github.com/resident-labs/dyna/engine/githubaccount"
	"github.com/resident-labs/dyna/engine/githubmcp"
	"github.com/resident-labs/dyna/engine/githubwrites"
	"github.com/resident-labs/dyna/engine/prs"
)

type accountToolStore interface {
	enginegit.RoomRepositories
	OwnsPR(context.Context, contract.RepoName, contract.SessionID, int) (bool, error)
}

// defaultBranch looks up the default branch of a repository (Mirror.DefaultBranch).
type defaultBranch = func(context.Context, contract.RepoName) (string, error)

// The two protocols use the same credential resolver, account client, quotas and ownership checks.
func accountClient(ctx context.Context, room contract.RoomID, credentials *githubaccount.Resolver, clients *prs.Accounts) (*prs.Client, error) {
	token, login, err := credentials.Room(ctx, room)
	if err != nil {
		return nil, err
	}
	if login != "" {
		login += " of room " + string(room)
	}
	return clients.Client(token, login), nil
}

func accountGuard(st accountToolStore, defaultBranch defaultBranch, client *prs.Client) githubwrites.Guard {
	return githubwrites.Guard{API: client.Endpoint, Base: client.Reads(client.Transport),
		Owns: func(ctx context.Context, repo contract.RepoName, number int) (bool, error) {
			return st.OwnsPR(ctx, repo, githubwrites.SessionFrom(ctx), number)
		}, CanPush: func(ctx context.Context, repo contract.RepoName, branch string) (bool, error) {
			base, err := defaultBranch(ctx, repo)
			if err != nil {
				return false, err
			}
			return enginegit.CanRunActions(ctx, st, githubwrites.AllowedFrom(ctx), base, repo, githubwrites.SessionFrom(ctx), branch)
		}}
}

func accountGH(st accountToolStore, defaultBranch defaultBranch, credentials *githubaccount.Resolver, clients *prs.Accounts, room contract.RoomID) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client, err := accountClient(r.Context(), room, credentials, clients)
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		guard := accountGuard(st, defaultBranch, client)
		guard.ServeCLI(w, r, client.Token, room)
	})
}

func accountTools(ctx context.Context, st accountToolStore, defaultBranch defaultBranch, credentials *githubaccount.Resolver, clients *prs.Accounts, builders ...func(*prs.Client) (http.Handler, error)) http.Handler {
	type cached struct {
		once    sync.Once
		handler http.Handler
		err     error
	}
	var handlers sync.Map // account client to its one MCP handler and read semaphore
	build := func(client *prs.Client) (http.Handler, error) {
		guard := accountGuard(st, defaultBranch, client)
		return githubmcp.Handler(ctx, client.Token, guard.Base, guard.Owns, guard.CanPush)
	}
	if len(builders) > 0 {
		build = builders[0]
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, err := st.Session(r.Context(), githubwrites.SessionFrom(r.Context()))
		if err != nil {
			http.Error(w, "GitHub caller unavailable", http.StatusServiceUnavailable)
			return
		}
		client, err := accountClient(r.Context(), session.Room, credentials, clients)
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		value, _ := handlers.LoadOrStore(client, &cached{})
		held := value.(*cached)
		held.once.Do(func() { held.handler, held.err = build(client) })
		if held.err != nil {
			handlers.CompareAndDelete(client, held)
			http.Error(w, "GitHub tools unavailable", http.StatusServiceUnavailable)
			return
		}

		held.handler.ServeHTTP(w, r)
	})
}

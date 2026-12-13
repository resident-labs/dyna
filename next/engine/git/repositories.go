package git

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// RoomRepositories is implemented by the room store.
type RoomRepositories interface {
	RoomRepos(context.Context, contract.RoomID) ([]contract.RoomRepo, error)
	Session(context.Context, contract.SessionID) (store.Session, error)
	OwnsPRBranch(context.Context, contract.RepoName, contract.SessionID, string) (bool, error)
	ResumedSessions(context.Context, contract.RepoName, contract.SessionID) ([]contract.SessionID, error)
	SessionBranches(context.Context, contract.RepoName, contract.SessionID) ([]string, error)
	BranchHolder(context.Context, contract.RepoName, string) (contract.SessionID, error)
	RecordPushedBranches(context.Context, contract.RepoName, contract.RepoName, contract.SessionID, []string, time.Time) error
	ClaimBranch(context.Context, contract.RepoName, contract.SessionID, string, map[string]bool, time.Time) (string, error)
}

// Hosts supplies the cache connection.
type Hosts interface {
	CacheHost(context.Context, contract.HostName) (CacheHost, error)
}

type Repositories struct {
	Rooms  RoomRepositories
	Hosts  Hosts
	Mirror *Mirror
}

func (r *Repositories) RemoteBranch(ctx context.Context, repo contract.RepoName, branch string) (bool, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return r.Mirror.remoteBranch(ctx, repo, branch)
}

// Seed is Get for a session's first setup: it refreshes from GitHub first, and the notice says when that did not happen.
func (r *Repositories) Seed(ctx context.Context, session contract.SessionID, host contract.HostName) ([]contract.BoxRepo, string, error) {
	selected, err := r.Rooms.Session(ctx, session)
	if err != nil || selected.Repo == "" {
		return nil, "", err
	}
	cache, err := r.Hosts.CacheHost(ctx, host)
	if err != nil {
		return nil, "", err
	}
	item, notice, err := r.Mirror.Seed(ctx, cache, selected.Repo)
	if err != nil {
		return nil, "", err
	}
	recorded, err := r.Rooms.SessionBranches(ctx, selected.Repo, session)
	if err != nil {
		return nil, "", err
	}
	if item.Branch, err = r.branch(ctx, session, selected, recorded); err != nil {
		return nil, "", err
	}
	return []contract.BoxRepo{item}, notice, nil
}

func (r *Repositories) Get(ctx context.Context, session contract.SessionID, host contract.HostName, fetch bool) ([]contract.BoxRepo, error) {
	selected, err := r.Rooms.Session(ctx, session)
	if err != nil {
		return nil, err
	}
	if selected.Repo == "" {
		return nil, nil
	}
	cache, err := r.Hosts.CacheHost(ctx, host)
	if err != nil {
		return nil, err
	}
	recorded, err := r.Rooms.SessionBranches(ctx, selected.Repo, session)
	if err != nil {
		return nil, err
	}
	// A replacement's last push may be newer than even a warm mirror. Join
	// only a fetch begun after this request, then push its refs to the new host.
	reuse := fetchReuse
	if len(recorded) > 0 {
		reuse = 0
	}
	item, err := r.Mirror.prepare(ctx, cache, selected.Repo, fetch, reuse)
	if err != nil {
		return nil, err
	}
	if item.Branch, err = r.branch(ctx, session, selected, recorded); err != nil {
		return nil, err
	}
	return []contract.BoxRepo{item}, nil
}

// Unavailable is the names no session is given on repo: main, master, HEAD, the repository's default branch and every branch
// the mirror holds. The engine names sessions by it and the owner's set-branch is refused by it. It asks GitHub for nothing.
func (r *Repositories) Unavailable(ctx context.Context, repo contract.RepoName) (map[string]bool, error) {
	base, err := r.Mirror.Default(ctx, repo)
	if err != nil {
		return nil, err
	}
	remote, err := r.Mirror.Branches(ctx, repo)
	if err != nil {
		return nil, err
	}
	unavailable := map[string]bool{"main": true, "master": true, "HEAD": true, base: true}
	for _, name := range remote {
		unavailable[name] = true
	}
	return unavailable, nil
}

var dotRun = regexp.MustCompile(`\.{2,}`)

// branch returns the session's recorded branch on its repository, recording its name first if it has none: the session
// name, made valid for git, with a suffix when the mirror, a protected name or another session has it.
func (r *Repositories) branch(ctx context.Context, session contract.SessionID, selected store.Session, recorded []string) (string, error) {
	if len(recorded) > 0 {
		return recorded[0], nil
	}
	unavailable, err := r.Unavailable(ctx, selected.Repo)
	if err != nil {
		return "", err
	}
	wanted := dotRun.ReplaceAllString(selected.Name, "-")
	if strings.HasSuffix(wanted, ".lock") {
		wanted = strings.TrimSuffix(wanted, ".lock") + "-lock"
	}
	if strings.HasSuffix(wanted, ".") {
		wanted += "-"
	}
	return r.Rooms.ClaimBranch(ctx, selected.Repo, session, wanted, unavailable, time.Now())
}

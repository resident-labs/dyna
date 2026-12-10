package store

import (
	"context"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// A child woken by its PR's CI or by its own scheduled wake gives the final response of that turn to its parent, which
// would otherwise never hear the result. Root, with no parent, still owes nobody.
func TestNoticeTurnAnswersTheParent(t *testing.T) {
	for _, mode := range []string{"pr", "schedule", "root"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			now := time.Unix(1000, 0)
			s, err := Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Close() })
			if err := s.CreateRoom(ctx, "room", "room", now); err != nil {
				t.Fatal(err)
			}
			if _, err = s.writer.ExecContext(ctx, "INSERT INTO sessions(id,room,name,profile,state,goal,created_at,parent) VALUES('parent','room','parent','p','open','',0,NULL),('child','room','child','p','open','',0,'parent'); INSERT INTO boxes(id,session,image,size,state,reason,slice,created_at,updated_at) VALUES('a','parent','','agent','ready','','',0,0),('b','child','','agent','ready','','',0,0)"); err != nil {
				t.Fatal(err)
			}
			session := contract.SessionID("child")
			if mode == "root" {
				session = "parent"
			}
			switch mode {
			case "pr", "root":
				if _, err := s.writer.ExecContext(ctx, `INSERT INTO pr_owners(repo,number,session,goal,approved_head) VALUES('owner/repo',1,?,'','')`, session); err != nil {
					t.Fatal(err)
				}
				pr := contract.PrSummary{Repo: "owner/repo", Number: 1, State: contract.PrOpen, Head: "head", CI: contract.PrCISuccess}
				change := contract.PrChange{PR: pr, Kinds: []contract.PrChangeKind{contract.PrChangeCIPassed}}
				if err := s.ApplyPRPoll(ctx, GitHubPass{PRs: []PRUpdate{{PR: pr, Was: contract.PrOpen, Change: &change}}}, now); err != nil {
					t.Fatal(err)
				}
			case "schedule":
				if _, err = s.writer.Exec("INSERT INTO subscriptions(id,scope,session,every_ms,wake_kind,wake_id,run_image,run_size,created_at,due_at) VALUES('sub','session','child',60000,'session','child','','',0,?)", now.UnixMilli()); err != nil {
					t.Fatal(err)
				}
				sub := Subscription{Subscription: contract.Subscription{ID: "sub", Scope: contract.ScopeSession, Session: "child", Wake: "child"}, Period: time.Minute, DueAt: now}
				e := contract.Event{ID: "scheduled", Room: "room", Time: now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.HookDue{Subscription: "sub"}}
				if err = s.FireScheduledWake(ctx, sub, e); err != nil {
					t.Fatal(err)
				}
			}
			start := contract.Event{ID: "start", Time: now, Room: "room", From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.TurnStarted{}}
			if _, _, _, err := s.Dispatch(ctx, session, "turn", start, false); err != nil {
				t.Fatal(err)
			}
			from := contract.Principal{Kind: contract.PrincipalSession, Session: session}
			end := contract.Event{ID: "end", Time: now, Room: "room", From: from, Body: contract.TurnEnded{Session: session, Turn: "turn", Outcome: contract.TurnCompleted, Final: "CI is green; done."}}
			if err := s.EndTurn(ctx, session, contract.TurnOutputRequest{Turn: "turn", Outcome: contract.TurnCompleted, Final: "CI is green; done."}, end); err != nil {
				t.Fatal(err)
			}
			events, err := s.Events(ctx, "room", 0, 100, []contract.EventType{"turn.ended"})
			if err != nil || len(events) != 1 {
				t.Fatalf("events %+v %v", events, err)
			}
			replies := events[0].Body.(contract.TurnEnded).Replies
			var delivered int
			if err := s.Read().QueryRow("SELECT count(*) FROM deliveries WHERE seq=? AND to_id='parent' AND wake=1", events[0].Seq).Scan(&delivered); err != nil {
				t.Fatal(err)
			}
			if mode == "root" {
				if len(replies) != 0 || delivered != 0 {
					t.Fatalf("root answered %+v, delivered %d", replies, delivered)
				}
				return
			}
			parent := contract.ReplyChannel{Kind: contract.ReplyFinal, Target: contract.Principal{Kind: contract.PrincipalSession, Session: "parent"}, Home: contract.Conversation{Kind: contract.ConversationFeed}}
			if len(replies) != 1 || replies[0].Reply != parent || delivered != 1 {
				t.Fatalf("replies %+v, delivered %d", replies, delivered)
			}
		})
	}
}

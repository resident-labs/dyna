package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

func TestJobEndInheritsReply(t *testing.T) {
	for _, mode := range []string{"parent", "owner", "two", "open", "unnamed", "silent", "detached sibling", "legacy host"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			channel := contract.ReplyChannel{Kind: contract.ReplyFinal, Target: endTurnParent, Home: endTurnFeed, ReplyTo: "input0"}
			restored := mode == "detached sibling" || mode == "legacy host"
			if mode == "owner" || restored {
				channel.Target = endTurnOwner
				channel.Home = endTurnDM
			}
			s, _ := endTurnFixture(t, []contract.ReplyChannel{channel}, contract.PostCreated{})
			jobs := []contract.ShellJobID{"j"}
			if mode == "two" || mode == "open" || mode == "detached sibling" {
				jobs = append(jobs, "k")
			}
			if mode == "unnamed" {
				jobs = nil
			}
			var hosts []contract.ShellJobID
			if restored {
				hosts = jobs
			}
			end := contract.Event{ID: "end", Room: "room", From: endTurnChild, Time: time.Unix(1001, 0), Body: contract.TurnEnded{Session: "child", Turn: "turn", Outcome: contract.TurnCompleted, Jobs: jobs, HostJobs: hosts}}
			count := len(jobs)
			if mode == "unnamed" {
				count = 1 // Legacy agents report only the count.
			}
			if err := s.EndTurn(ctx, "child", contract.TurnOutputRequest{Turn: "turn", Outcome: contract.TurnCompleted, ShellJobs: count, Jobs: jobs, HostJobs: hosts}, end); err != nil {
				t.Fatal(err)
			}
			if mode == "open" {
				start := contract.Event{ID: "start2", Room: "room", Time: time.Unix(1002, 0), From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.TurnStarted{}}
				if _, _, _, err := s.Dispatch(ctx, "child", "turn2", start, false); err != nil {
					t.Fatal(err)
				}
			}
			ends := []contract.ShellJobID{"j"}
			if mode == "two" || mode == "open" {
				ends = append(ends, "k")
			}
			if restored {
				if mode == "legacy host" {
					// A later status turn repeated the old ID. Its input isn't
					// the one that launched the job and needs the final reply.
					if _, err := s.writer.Exec(`INSERT INTO events(id,room,at,from_kind,from_id,type,body)
 VALUES('status','room',1002,'session','child','turn.ended','{"turn":"status","jobs":["j"],"hostJobs":["j"]}')`); err != nil {
						t.Fatal(err)
					}
					ends[0] = "job_123456789abc"
				}
				if err := s.NoteBoxHello(ctx, "b", contract.BoxHelloRequest{Workspace: "new", HostJobs: true}, "", contract.BoxHostJob{Job: ends[0]}); err != nil {
					t.Fatal(err)
				}
			}
			for i, job := range ends {
				ev := contract.Event{ID: contract.EventID(fmt.Sprintf("job%d", i)), Room: "room", From: endTurnChild, Time: time.Unix(1003, 0), Body: contract.ShellJobEnded{Session: "child", Job: job}}
				if err := s.ShellJobEnded(ctx, "child", job, ev, false); err != nil {
					t.Fatal(err)
				}
				var kind contract.ReplyKind
				if err := s.Read().QueryRow("SELECT reply_kind FROM deliveries d JOIN events e ON e.seq=d.seq WHERE e.id=?", ev.ID).Scan(&kind); err != nil {
					t.Fatal(err)
				}
				want := contract.ReplyFinal
				if mode == "unnamed" || i < len(ends)-1 {
					want = contract.ReplyNone
				}
				if kind != want {
					t.Fatalf("job %s reply %s want %s", job, kind, want)
				}
			}
			if mode == "unnamed" || mode == "open" {
				return
			}
			start := contract.Event{ID: "start2", Room: "room", Time: time.Unix(1004, 0), From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.TurnStarted{}}
			if _, _, _, err := s.Dispatch(ctx, "child", "turn2", start, false); err != nil {
				t.Fatal(err)
			}
			final := "done"
			if mode == "silent" {
				final = ""
			}
			ev := contract.Event{ID: "end2", Room: "room", Time: time.Unix(1005, 0), From: endTurnChild, Body: contract.TurnEnded{Session: "child", Turn: "turn2", Outcome: contract.TurnCompleted, Final: final}}
			if err := s.EndTurn(ctx, "child", contract.TurnOutputRequest{Turn: "turn2", Outcome: contract.TurnCompleted, Final: final}, ev); err != nil {
				t.Fatal(err)
			}
			events, err := s.Events(ctx, "room", 0, 100, []contract.EventType{"turn.ended"})
			if err != nil {
				t.Fatal(err)
			}
			body := events[len(events)-1].Body.(contract.TurnEnded)
			if len(body.Replies) != 1 || body.Replies[0].Reply != channel {
				t.Fatalf("replies %+v", body.Replies)
			}
			if channel.Target == endTurnParent {
				var wake bool
				if err := s.Read().QueryRow("SELECT wake FROM deliveries d JOIN events e ON e.seq=d.seq WHERE e.id='end2' AND d.to_id='parent'").Scan(&wake); err != nil || !wake {
					t.Fatalf("wake %v: %v", wake, err)
				}
			}
			if mode == "silent" {
				var n int
				if err := s.Read().QueryRow("SELECT COUNT(*) FROM checkins WHERE session='child' AND silent_turn IS NOT NULL").Scan(&n); err != nil || n != 0 {
					t.Fatalf("silent checkins %d: %v", n, err)
				}
			}
		})
	}
}

// The job server took a snapshot, then sent the silent end before compute
// submitted that snapshot. The stale count must not keep a reply outstanding.
func TestEndTurnReconcilesJobsThatAlreadyReported(t *testing.T) {
	for _, remaining := range []int{0, 1} {
		s, _ := endTurnFixture(t, []contract.ReplyChannel{{Kind: contract.ReplyFinal, Target: endTurnParent, Home: endTurnFeed}}, contract.PostCreated{})
		jobs := []contract.ShellJobID{"settled", "running"}[:remaining+1]
		if err := s.ShellJobEnded(t.Context(), "child", jobs[0], contract.Event{}, true); err != nil {
			t.Fatal(err)
		}
		body, _ := endChildTurn(t, s, contract.TurnOutputRequest{Outcome: contract.TurnCompleted, ShellJobs: len(jobs), Jobs: jobs, HostJobs: jobs})
		var sessionCount, turnCount int
		if err := s.Read().QueryRow(`SELECT s.shell_jobs,t.shell_jobs FROM sessions s JOIN turns t ON t.session=s.id WHERE t.id='turn'`).Scan(&sessionCount, &turnCount); err != nil {
			t.Fatal(err)
		}
		owed, err := s.RepliesOwed(t.Context(), "child")
		if err != nil || sessionCount != remaining || turnCount != remaining || body.ShellJobs != remaining || len(body.Jobs) != remaining || len(body.HostJobs) != remaining || (body.WaitingNotice != "") != (remaining != 0) || len(owed) != remaining {
			t.Fatalf("want %d jobs, got session=%d turn=%d event=%+v replies owed=%+v: %v", remaining, sessionCount, turnCount, body, owed, err)
		}
	}
}

// What a script says with notify wakes its agent, reaches one that works, and stays when a status or the end follows.
func TestScriptNotify(t *testing.T) {
	ctx := context.Background()
	s, _ := endTurnFixture(t, nil, contract.PostCreated{})
	say := func(id contract.EventID, text string) {
		t.Helper()
		if err := s.ShellJobRunning(ctx, "child", "j", contract.Event{ID: id, Room: "room", From: endTurnChild, Time: time.Unix(1001, 0), Body: contract.ShellJobRunning{Session: "child", Job: "j", Text: text}}); err != nil {
			t.Fatal(err)
		}
	}
	say("one", "found it")
	say("status", "")
	say("two", "and more")
	if err := s.ShellJobEnded(ctx, "child", "j", contract.Event{ID: "end", Room: "room", From: endTurnChild, Time: time.Unix(1002, 0), Body: contract.ShellJobEnded{Session: "child", Job: "j", End: contract.ShellJobEnd{Kind: contract.ShellJobExited}}}, false); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := s.writer.QueryRow(`SELECT group_concat(id||wake,' ') FROM (SELECT e.id,d.wake FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_id='child' AND e.type LIKE 'shell.job.%' ORDER BY d.seq)`).Scan(&got); err != nil || got != "one1 two1 end1" {
		t.Fatalf("%q %v", got, err)
	}
}

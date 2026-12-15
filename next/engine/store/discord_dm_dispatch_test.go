package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

func TestDiscordDMTakesATurnAlone(t *testing.T) {
	for _, name := range []string{"confined", "legacy DM", "owner DM"} {
		legacy := name != "confined"
		owner := name == "owner DM"
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			now := time.Unix(1000, 0)
			if err := s.CreateRoom(ctx, "room", "room", now); err != nil {
				t.Fatal(err)
			}
			if _, err := s.writer.Exec(`INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('s','room','s','p','open','',0); INSERT INTO boxes(id,session,image,size,state,reason,slice,created_at,updated_at) VALUES('b','s','','agent','ready','','',0,0)`); err != nil {
				t.Fatal(err)
			}
			input := func(id, channel string, direct bool) {
				t.Helper()
				if err := s.DiscordInput(ctx, contract.Event{ID: contract.EventID(id), Room: "room", Time: now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.DiscordMessage{Channel: channel, Message: id, Confined: direct && !legacy, Direct: direct && legacy, Owner: direct && owner}}, "s"); err != nil {
					t.Fatal(err)
				}
			}
			notice := func(id string) {
				t.Helper()
				_, err := s.Post(ctx, contract.Event{ID: contract.EventID(id), Room: "room", Time: now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.SessionNotice{Session: "s", Text: id}}, []contract.Delivery{{To: contract.Principal{Kind: contract.PrincipalSession, Session: "s"}, Surface: contract.SurfaceEngine, Wake: true}})
				if err != nil {
					t.Fatal(err)
				}
			}
			dispatch := func(id string, replay bool) []FeedInput {
				t.Helper()
				_, inputs, _, err := s.Dispatch(ctx, "s", contract.TurnID(id), contract.Event{ID: contract.EventID("start-" + id), Room: "room", Time: now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.TurnStarted{}}, replay)
				if err != nil {
					t.Fatal(err)
				}
				return inputs
			}
			input("dm", "500", true)
			notice("notice")
			if owner {
				inputs := dispatch("ownerturn", false)
				if len(inputs) != 2 {
					t.Fatal("owner DM isolated", inputs)
				}
				return
			}
			input("server", "200", false)
			inputs := dispatch("dmturn", false)
			if len(inputs) != 1 || inputs[0].Reply.ReplyTo != "dm" {
				t.Fatal(inputs)
			}
			notice("steer")
			if inputs := dispatch("steering", false); len(inputs) != 0 {
				t.Fatal("DM turn accepted steering", inputs)
			}
			if inputs := dispatch("replay", true); len(inputs) != 1 || inputs[0].Reply.ReplyTo != "dm" {
				t.Fatal("replay mixed inputs", inputs)
			}
			end := contract.Event{ID: "end", Room: "room", Time: now, From: contract.Principal{Kind: contract.PrincipalSession, Session: "s"}, Body: contract.TurnEnded{Session: "s", Turn: "dmturn", Outcome: contract.TurnCompleted, Final: "answer"}}
			if err := s.EndTurn(ctx, "s", contract.TurnOutputRequest{Turn: "dmturn", Outcome: contract.TurnCompleted, Final: "answer"}, end); err != nil {
				t.Fatal(err)
			}
			out, ok, err := s.NextDiscordReply(ctx)
			if err != nil || !ok || out.Channel != "500" {
				t.Fatal(out, ok, err)
			}
			now = now.Add(2 * time.Minute)
			inputs = dispatch("next", false)
			if len(inputs) != 3 {
				t.Fatal("other inputs were lost", inputs)
			}
			for _, v := range inputs {
				if v.Reply.ReplyTo == "dm" {
					t.Fatal("DM reused", inputs)
				}
			}
		})
	}
}

func TestFailedConfinedDMDoesNotBlockFreshWork(t *testing.T) {
	for _, name := range []string{"owner", "channel", "another DM", "scheduled retry"} {
		t.Run(name, func(t *testing.T) {
			r := newHandoffRig(t)
			r.hello("workspace")
			b := ConversationBinding{Harness: contract.HarnessPig}
			discord := func(id, channel string, confined bool) {
				t.Helper()
				if err := r.s.DiscordInput(r.ctx, contract.Event{ID: contract.EventID(id), Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.DiscordMessage{Channel: channel, Message: id, Confined: confined}}, "s"); err != nil {
					t.Fatal(err)
				}
			}
			discord("failed", "500", true)
			first, inputs := r.dispatch("first", b, false)
			if len(inputs) != 1 || inputs[0].Reply.ReplyTo != "failed" {
				t.Fatal(inputs)
			}
			if err := r.s.DeliveryDone(r.ctx, "s", inputs[0].Seq); err != nil {
				t.Fatal(err)
			}
			cause := contract.CauseHarnessFailed
			if name == "scheduled retry" {
				cause = contract.CauseModelFailed
			}
			r.end(first.Turn, contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: cause})
			r.now = r.now.Add(time.Hour)
			if got := r.start("unscheduled"); got != "" {
				t.Fatalf("started an unscheduled retry: %s", got)
			}
			var want contract.EventID
			switch name {
			case "owner":
				r.owner("private work")
			case "scheduled retry":
				if err := r.s.WakeModelRetries(r.ctx, r.now); err != nil {
					t.Fatal(err)
				}
				want = "failed"
			default:
				discord("fresh", "200", name == "another DM")
				want = "fresh"
			}
			fresh, work := r.dispatch("next", b, false)
			if len(work) != 1 || work[0].Reply.ReplyTo != want {
				t.Fatalf("mixed reply targets: %+v", work)
			}
			r.end(fresh.Turn, contract.TurnOutputRequest{Outcome: contract.TurnCompleted, Final: "answer"})
			if out, ok, err := r.s.NextDiscordReply(r.ctx); err != nil || ok != (want != "") || ok && out.Message != string(want) {
				t.Fatalf("wrong destination: %+v %v", out, err)
			}
			r.now = r.now.Add(time.Hour)
			if err := r.s.WakeModelRetries(r.ctx, r.now); err != nil {
				t.Fatal(err)
			}
			if got := r.start("again"); got != "" {
				t.Fatalf("retried without a new wake: %s", got)
			}
		})
	}
}

func TestRetryBelongsToItsFailedTurn(t *testing.T) {
	for _, scenario := range []string{"dormant DM", "scheduled DM", "two schedules", "upgrade", "cancelled", "exhausted"} {
		t.Run(scenario, func(t *testing.T) {
			r := newHandoffRig(t)
			r.hello("workspace")
			b := ConversationBinding{Harness: contract.HarnessPig}
			take := func(id contract.TurnID, want contract.EventID) {
				t.Helper()
				_, work := r.dispatch(id, b, false)
				if len(work) != 1 || work[0].Reply.ReplyTo != want {
					t.Fatalf("%s: wrong input: %+v", id, work)
				}
				if err := r.s.DeliveryDone(r.ctx, "s", work[0].Seq); err != nil {
					t.Fatal(err)
				}
			}
			if err := r.s.DiscordInput(r.ctx, contract.Event{ID: "dm", Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.DiscordMessage{Channel: "500", Message: "dm", Confined: true}}, "s"); err != nil {
				t.Fatal(err)
			}
			take("first", "dm")
			cause := contract.CauseModelFailed
			if scenario == "dormant DM" || scenario == "upgrade" {
				cause = contract.CauseHarnessFailed
			}
			r.end("first", contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: cause})
			sweep := func() {
				t.Helper()
				if err := r.s.WakeModelRetries(r.ctx, r.now); err != nil {
					t.Fatal(err)
				}
			}
			switch scenario {
			case "cancelled":
				if stopping, running, err := r.s.RequestTurnStop(r.ctx, "s", r.now); err != nil || !stopping || running {
					t.Fatalf("stop: %v %v %v", stopping, running, err)
				}
			case "exhausted":
				for i := range 8 {
					r.now = r.now.Add(time.Hour)
					sweep()
					id := contract.TurnID(fmt.Sprintf("attempt-%d", i))
					take(id, "dm")
					r.end(id, contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed})
				}
			}
			r.now = r.now.Add(time.Minute)
			r.owner("private work")
			take("second", "")
			if scenario == "scheduled DM" {
				r.end("second", contract.TurnOutputRequest{Outcome: contract.TurnCompleted, Final: "private"})
			} else {
				r.end("second", contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed})
			}
			if scenario == "upgrade" {
				// A pre-upgrade session had only its timer and the event record
				// of the last turn. Rebuild its delivery ownership from those.
				r.s.upgradeModelRetries(t)
			}
			r.now = r.now.Add(4 * time.Minute)
			sweep()
			if scenario == "scheduled DM" || scenario == "two schedules" {
				take("dm-retry", "dm")
				r.end("dm-retry", contract.TurnOutputRequest{Outcome: contract.TurnCompleted, Final: "dm answer"})
			}
			r.now = r.now.Add(time.Minute)
			sweep()
			if scenario != "scheduled DM" {
				take("owner-retry", "")
				r.end("owner-retry", contract.TurnOutputRequest{Outcome: contract.TurnCompleted, Final: "private answer"})
			}
			r.now = r.now.Add(time.Hour)
			sweep()
			if got := r.start("again"); got != "" {
				t.Fatalf("unexpected retry: %s", got)
			}
		})
	}
}

func TestRetryReleaseFollowsFailedDeliveryAcrossHarnessChanges(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		t.Run(fmt.Sprintf("upgrade=%t", upgrade), func(t *testing.T) {
			r := newHandoffRig(t)
			r.computeHello("compute")
			agy := ConversationBinding{Harness: contract.HarnessAgy, Activation: r.s.activateForTurn(t, contract.ProviderAgy, "A", r.now)}
			pig := ConversationBinding{Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "P", r.now)}
			if err := r.s.DiscordInput(r.ctx, contract.Event{ID: "dm", Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.DiscordMessage{Channel: "500", Message: "dm", Confined: true}}, "s"); err != nil {
				t.Fatal(err)
			}
			first, _ := r.dispatch("first", agy, false)
			r.end(first.Turn, contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed, OneWake: true, ModelRetryAfterSeconds: 3600})
			if upgrade {
				r.s.upgradeModelRetries(t)
			}
			r.now = r.now.Add(time.Minute)
			r.owner("owner")
			second, work := r.dispatch("second", pig, false)
			if len(work) != 1 || work[0].Reply.ReplyTo != "" {
				t.Fatalf("mixed DM: %+v", work)
			}
			r.end(second.Turn, contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed})
			r.now = r.now.Add(time.Minute)
			if err := r.s.ReleaseModelRetries(r.ctx, r.now); err != nil {
				t.Fatal(err)
			}
			if err := r.s.WakeModelRetries(r.ctx, r.now); err != nil {
				t.Fatal(err)
			}
			third, work := r.dispatch("retry-owner", pig, false)
			if len(work) != 1 || work[0].Reply.ReplyTo != "" {
				t.Fatalf("proxy release took DM: %+v", work)
			}
			r.end(third.Turn, contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
			r.now = r.now.Add(time.Minute)
			if err := r.s.ClearACPLimit(r.ctx, "A", r.now); err != nil {
				t.Fatal(err)
			}
			if err := r.s.WakeModelRetries(r.ctx, r.now); err != nil {
				t.Fatal(err)
			}
			_, work = r.dispatch("retry-dm", agy, false)
			if len(work) != 1 || work[0].Reply.ReplyTo != "dm" {
				t.Fatalf("agy retry missing: %+v", work)
			}
		})
	}
}

func TestDeferredDMDoesNotReportOrMaskAnOwnerFailure(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		t.Run(fmt.Sprintf("upgrade=%t", upgrade), func(t *testing.T) {
			r := newHandoffRig(t)
			if _, err := r.s.writer.Exec(`INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('parent','r','parent','p','open','',0);
 INSERT INTO boxes(id,session,image,size,state,reason,slice,created_at,updated_at) VALUES('parent-box','parent','','agent','ready','','',0,0);
 UPDATE sessions SET parent='parent' WHERE id='s'`); err != nil {
				t.Fatal(err)
			}
			f := &failureRig{t: t, ctx: r.ctx, s: r.s}
			check := func(phase string, want int) {
				t.Helper()
				f.now = r.now
				f.tick()
				f.tick()
				rooms, _, err := r.s.RoomList(r.ctx)
				if err != nil {
					t.Fatal(err)
				}
				if got := f.notices("parent"); len(got) != want || rooms.Rooms[0].Failed != want {
					t.Errorf("%s: notices=%v failed=%d, want %d", phase, got, rooms.Rooms[0].Failed, want)
				}
			}
			if err := r.s.DiscordInput(r.ctx, contract.Event{ID: "dm", Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.DiscordMessage{Channel: "500", Message: "dm", Confined: true}}, "s"); err != nil {
				t.Fatal(err)
			}
			if r.start("dm-attempt") == "" {
				t.Fatal("no DM turn")
			}
			r.end("dm-attempt", contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed})
			if upgrade {
				r.s.upgradeModelRetries(t)
			}
			check("DM awaiting retry", 0)
			r.now = r.now.Add(time.Minute)
			r.owner("private work")
			if r.start("owner") == "" {
				t.Fatal("no owner turn")
			}
			check("owner active", 0)
			r.end("owner", contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseHarnessFailed})
			check("terminal owner failure", 1)
			r.now = r.now.Add(4 * time.Minute)
			if err := r.s.WakeModelRetries(r.ctx, r.now); err != nil {
				t.Fatal(err)
			}
			if r.start("retry") == "" {
				t.Fatal("DM lost its retry")
			}
			check("DM retry active", 1)
		})
	}
}

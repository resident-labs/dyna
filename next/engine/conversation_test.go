package engine

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// A compute reconnect may replay a turn to the existing model stream but
// never delivers a governed start on the workspace channel itself.
func modelStarts(t *testing.T, s *Service) <-chan contract.TurnStart {
	t.Helper()
	ctx := t.Context()
	host := &fixtureRuntime{messages: make(chan contract.BoxMessage)}
	s.SetRuntime(ctx, ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		return fixtureStream{messages: m, lost: lost}
	})
	starts := make(chan contract.TurnStart, 8)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case message := <-host.messages:
				if start, ok := message.Body.(contract.TurnStart); ok {
					select {
					case starts <- start:
					case <-ctx.Done():
						return
					}
				}
			}
		}
	}()
	return starts
}

// The model ID is identical on these two profiles. Only the provider changes.
// Keep the running turn and its replies through disconnect, then recover on the
// new provider without sending an acknowledged failed input to a fresh ledger.
func TestConversationProviderSwitchOnTheTurnStream(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	sid := startOn(t, s, room, "bound", "other", "hermeslab")
	readySession(t, s, sid)
	caller := boxCaller(sid)
	activateTestModel(t, s)
	if _, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{Workspace: "workspace", Conversations: true, ComputeOnly: true}); p != nil {
		t.Fatal(p)
	}
	turns := modelStarts(t, s)
	_, disconnect := connectBox(t, s, ctx, sid, "")
	next := func() contract.TurnStart {
		t.Helper()
		select {
		case m := <-turns:
			return m
		case <-time.After(3 * time.Second):
			t.Fatal("missing turn")
			return contract.TurnStart{}
		}
	}
	original, p := s.Post(ctx, owner, contract.PostRequest{Room: room, Home: contract.Conversation{Kind: contract.ConversationDM, Session: sid}, Text: "do this only once"})
	if p != nil {
		t.Fatal(p)
	}
	first := next()
	if first.Conversation == nil || first.Conversation.Generation == "" || first.Conversation.Recovery != "" || first.Model.Provider != contract.ModelProviderOpenAI {
		t.Fatalf("first turn %+v", first)
	}
	if _, p := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: sid, Profile: "test"}); p != nil {
		t.Fatal(p)
	}
	disconnect()
	wakeSession(t, s, ctx, room, sid)
	connectBox(t, s, ctx, sid, "")
	replay := next()
	if replay.Turn != first.Turn || replay.Model != first.Model || *replay.Conversation != *first.Conversation || len(replay.Inputs) != len(first.Inputs) {
		t.Fatalf("changed on replay: %+v", replay)
	}
	if _, p := s.DeliveryDone(ctx, caller, contract.DeliveryDoneRequest{Delivery: contract.DeliverySeq(original.Seq)}); p != nil {
		t.Fatal(p)
	}
	if _, p := s.TurnOutput(ctx, caller, contract.TurnOutputRequest{Turn: first.Turn, Outcome: contract.TurnFailed, Cause: contract.CauseHarnessFailed, Error: "lost", ShellJobs: 1, Jobs: []contract.ShellJobID{testJob}}); p != nil {
		t.Fatal(p)
	}
	fresh := next()
	if fresh.Conversation == nil || fresh.Conversation.Generation == first.Conversation.Generation || fresh.Model.Provider != contract.ModelProviderAnthropic || !strings.Contains(fresh.Conversation.Recovery, string(first.Turn)) || !strings.Contains(fresh.Conversation.Recovery, "Same workspace") || !strings.Contains(fresh.Conversation.Recovery, "reported: 1") {
		t.Fatalf("recovery: %+v", fresh)
	}
	found := false
	for _, input := range fresh.Inputs {
		if strings.Contains(input.Text, "do this only once") {
			t.Fatal("replayed an acknowledged input")
		}
		if input.Delivery == contract.DeliverySeq(original.Seq) {
			found = true
			if input.Reply != first.Inputs[0].Reply {
				t.Fatalf("changed reply: %+v", input)
			}
		}
	}
	if !found {
		t.Fatal("lost original reply obligation")
	}
	if s.Stale(sid) {
		t.Fatal("provider change scheduled a compute replacement")
	}
}

func TestClearKeepsAcknowledgedReplyWithoutReplayingItsContents(t *testing.T) {
	for _, mode := range []string{"legacy", "conversation"} {
		t.Run(mode, func(t *testing.T) {
			s, room, _, owner := agySetup(t)
			ctx := t.Context()
			sid := startOn(t, s, room, "cleared", "other", "hermeslab")
			readySession(t, s, sid)
			caller := boxCaller(sid)
			var model <-chan contract.TurnStart
			if mode == "conversation" {
				activateTestModel(t, s)
				model = modelStarts(t, s)
				if _, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{Workspace: "workspace", Conversations: true, ComputeOnly: true}); p != nil {
					t.Fatal(p)
				}
			}
			post, p := s.Post(ctx, owner, contract.PostRequest{Room: room, Home: contract.Conversation{Kind: contract.ConversationDM, Session: sid}, Text: "pre-clear command"})
			if p != nil {
				t.Fatal(p)
			}
			start := func() contract.TurnStart {
				t.Helper()
				turns, disconnect := connectBox(t, s, ctx, sid, "")
				defer disconnect()
				if mode == "conversation" {
					turns = model
				}
				select {
				case v := <-turns:
					return v
				case <-time.After(3 * time.Second):
					t.Fatal("missing turn")
					return contract.TurnStart{}
				}
			}
			first := start()
			if _, p := s.DeliveryDone(ctx, caller, contract.DeliveryDoneRequest{Delivery: contract.DeliverySeq(post.Seq)}); p != nil {
				t.Fatal(p)
			}
			if _, p := s.TurnOutput(ctx, caller, contract.TurnOutputRequest{Turn: first.Turn, Outcome: contract.TurnFailed, Cause: contract.CauseHarnessFailed}); p != nil {
				t.Fatal(p)
			}
			if _, p := s.SessionClear(ctx, owner, contract.SessionClearRequest{Session: sid}); p != nil {
				t.Fatal(p)
			}
			if _, p := s.Post(ctx, owner, contract.PostRequest{Room: room, Text: "new work", Mentions: []string{"cleared"}}); p != nil {
				t.Fatal(p)
			}
			fresh := start()
			if fresh.Fresh != (mode == "legacy") {
				t.Fatalf("legacy clear signal for %s: %v", mode, fresh.Fresh)
			}
			if mode == "conversation" && (fresh.Conversation == nil || *fresh.Conversation != (contract.ConversationStart{Generation: string(fresh.Turn)})) {
				t.Fatalf("clear did not select an empty, fresh generation: %+v", fresh.Conversation)
			}
			if len(fresh.Inputs) != 2 || fresh.Inputs[1].Reply == first.Inputs[0].Reply || fresh.Inputs[0].Reply != first.Inputs[0].Reply || fresh.Inputs[0].Delivery != contract.DeliverySeq(post.Seq) || fresh.Inputs[0].Text != "[Dyna] Reply target retained after clear. No task attached." || len(fresh.Inputs[0].Files) > 0 {
				t.Fatalf("lost routing or leaked cleared input: %+v", fresh)
			}
			if again := start(); again.Turn != fresh.Turn || again.Fresh != fresh.Fresh || again.Inputs[0].Text != fresh.Inputs[0].Text {
				t.Fatalf("changed on reconnect: %+v", again)
			}
			got, e := s.TranscriptDigest(ctx, caller, contract.TranscriptDigestRequest{})
			if e != nil || len(got.Turns) != 1 || len(got.Turns[0].In) != 1 || strings.Contains(got.Turns[0].In[0], "pre-clear command") {
				t.Fatalf("digest: %+v %v", got, e)
			}
			if _, p := s.TurnOutput(ctx, caller, contract.TurnOutputRequest{Turn: fresh.Turn, Outcome: contract.TurnCompleted, Final: "done"}); p != nil {
				t.Fatal(p)
			}
			events, e := s.EventsList(ctx, owner, contract.EventsListRequest{Room: room, Types: []contract.EventType{"turn.ended"}})
			if e != nil {
				t.Fatal(e)
			}
			for _, event := range events.Events {
				end := event.Body.(contract.TurnEnded)
				if end.Turn == fresh.Turn {
					for _, reply := range end.Replies {
						if reply.Reply == first.Inputs[0].Reply {
							return
						}
					}
				}
			}
			t.Fatal("final missed original reply target")
		})
	}
}

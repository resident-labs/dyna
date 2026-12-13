package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// The model ID is identical on these two profiles. Only the provider changes.
// Keep the running turn and its replies through disconnect, then recover on the
// new provider without sending an acknowledged failed input to a fresh ledger.
func TestConversationProviderSwitchOnTheTurnStream(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	sid := startOn(t, s, room, "bound", "other", "hermeslab")
	readySession(t, s, sid)
	caller := boxCaller(sid)
	if _, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{Workspace: "workspace", Conversations: true}); p != nil {
		t.Fatal(p)
	}
	turns, disconnect := connectBox(t, s, ctx, sid, "")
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
	turns, _ = connectBox(t, s, ctx, sid, "")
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

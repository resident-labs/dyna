package engine

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/live"
)

// An agent's steps lie in files under agents/ in root's transcript folder. They show for the agent and are not among root's own.
func TestAnAgentsStepsShowForItAndNotAmongTheSessionsOwn(t *testing.T) {
	s, ctx, root := transcriptCaller(t)
	session, err := s.store.Session(ctx, root.Session)
	if err != nil {
		t.Fatal(err)
	}
	wake, problem := s.Post(ctx, ownerCaller, contract.PostRequest{Room: session.Room, Home: contract.Conversation{Kind: contract.ConversationDM, Session: root.Session}, Text: "wake"})
	if problem != nil {
		t.Fatal(problem)
	}
	input, err := s.store.EventID(ctx, wake.Seq)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.SeedEndedTurn(ctx, session.Room, root.Session, "turn_a", input, wake.Seq, time.Unix(1, 0), time.Unix(2, 0)); err != nil {
		t.Fatal(err)
	}
	user := fmt.Sprintf(`{"type":"message","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","deliveryId":"%d"}}`+"\n", wake.Seq)
	call := func(id, command string) string {
		return fmt.Sprintf(`{"type":"message","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"toolCall","id":%q,"name":"bash","arguments":{"command":%q}}]}}`+"\n", id, command)
	}
	if _, e := appendTranscript(s, ctx, root, "a.jsonl", 0, user+call("own", "root-step")); e != nil {
		t.Fatal(e)
	}
	// Two advisor calls in the one root turn, in one file.
	first := user + call("a1", "advisor-first")
	second := user + call("a2", "advisor-second")
	if _, e := appendTranscript(s, ctx, root, "agents/advisor/b.jsonl", 0, first+second); e != nil {
		t.Fatal(e)
	}
	for id, offset := range map[contract.AgentID]int64{"call_1": 0, "call_2": int64(len(first))} {
		if err := s.store.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT INTO agents(id,session,turn,name,state,started_at,transcript,start_offset) VALUES(?,?,'turn_a','advisor','completed',1,'agents/advisor/b.jsonl',?)`, id, root.Session, offset)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	commands := func(req contract.TranscriptReadRequest) string {
		read, e := s.TranscriptRead(ctx, root, req)
		if e != nil {
			t.Fatal(e)
		}
		var out string
		for _, turn := range read.Turns {
			for _, item := range turn.Items {
				out += item.Arguments + "\n"
			}
		}
		return out
	}
	own := commands(contract.TranscriptReadRequest{Session: root.Session})
	if !strings.Contains(own, "root-step") || strings.Contains(own, "advisor") {
		t.Fatalf("the session's own steps:\n%s", own)
	}
	one := commands(contract.TranscriptReadRequest{Session: root.Session, Agent: "call_1"})
	if !strings.Contains(one, "advisor-first") || strings.Contains(one, "advisor-second") || strings.Contains(one, "root-step") {
		t.Fatalf("the first call's steps:\n%s", one)
	}
	two := commands(contract.TranscriptReadRequest{Session: root.Session, Agent: "call_2"})
	if !strings.Contains(two, "advisor-second") || strings.Contains(two, "advisor-first") {
		t.Fatalf("the second call's steps:\n%s", two)
	}
	if _, e := s.TranscriptRead(ctx, root, contract.TranscriptReadRequest{Session: root.Session, Agent: "nonesuch"}); e == nil {
		t.Fatal("an unknown agent was read")
	}
}

// An old box can reconnect with an agent that no longer has a caller.
func TestLegacyAgentIsStoppedOnReconnectAndCannotPost(t *testing.T) {
	r := newGoalRig(t)
	if err := r.st.Write(r.ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO agents(id,session,turn,name,state,started_at) VALUES('call_1',?,'turn_a','advisor','running',1)`, r.root)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	handle, _ := r.s.live.CreateSession(r.root)
	handle.Lock()
	channel := live.NewChannel(func() {})
	handle.SetChannel(channel)
	handle.Unlock()
	r.s.stopOrphanedAgents(r.ctx, r.root)
	select {
	case message := <-channel.Agents():
		if stop, ok := message.Body.(contract.AgentStop); !ok || stop.ID != "call_1" {
			t.Fatalf("the box was sent %+v", message.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the box was never told to stop")
	}
	if a, err := r.st.Agent(r.ctx, "call_1"); err != nil || a.State != "stopped" {
		t.Fatalf("legacy agent: %+v %v", a, err)
	}
	if _, e := r.s.AgentPost(r.ctx, asSession(r.root), contract.AgentPostRequest{ID: "call_1", Text: "late"}); e == nil {
		t.Fatal("legacy agent could post")
	}
}

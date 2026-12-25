package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

func TestCompactRuntimeUsesSettledDeliveries(t *testing.T) {
	r := newTreeRig(t)
	r.s.SetLayout(box.Layout{Data: t.TempDir()})
	r.agentWorkspace(r.child, "workspace", contract.HarnessPig)
	caller := asSession(r.child)
	post := func(to contract.SessionID, text string) contract.DeliverySeq {
		t.Helper()
		p, problem := r.s.Post(r.ctx, ownerCaller, contract.PostRequest{Room: r.room, Home: contract.Conversation{Kind: contract.ConversationDM, Session: to}, Text: text})
		if problem != nil {
			t.Fatal(problem)
		}
		return contract.DeliverySeq(p.Seq)
	}
	dispatch := func(turn contract.TurnID) store.SessionDispatch {
		t.Helper()
		r.advance(time.Minute)
		start, err := r.s.event(r.room, contract.Principal{Kind: contract.PrincipalEngine}, contract.TurnStarted{})
		if err != nil {
			t.Fatal(err)
		}
		d, err := r.st.DispatchConversation(r.ctx, r.child, turn, start, false, false, store.ConversationPlan{
			Admission: store.Admission{Profile: "test"}, Binding: store.ConversationBinding{Harness: contract.HarnessPig},
		})
		if err != nil || d.Turn == "" {
			t.Fatalf("dispatch %s: %+v, %v", turn, d, err)
		}
		return d
	}
	post(r.child, "cleared request")
	first := dispatch("before")
	r.end(r.child, first.Turn, contract.TurnCompleted, "", "cleared result")
	if _, p := r.s.SessionClear(r.ctx, ownerCaller, contract.SessionClearRequest{Session: r.child}); p != nil {
		t.Fatal(p)
	}
	if got, err := CompactRuntime(r.ctx, r.st, r.s.layout, r.child, "", first.Conversation, "old handoff"); err != nil || got != "" {
		t.Fatalf("pending clear: %q %v", got, err)
	}
	if _, p := r.s.TodoSet(r.ctx, caller, contract.TodoSetRequest{Steps: []contract.TodoStep{{Text: "resolve remaining conflicts", State: contract.TodoOpen}}}); p != nil {
		t.Fatal(p)
	}
	initial := post(r.child, "Reconcile the March ledger. Authorization: Bearer fixture_example_987654321")
	returned := post(r.child, "offered but returned")
	d := dispatch("after")
	if err := r.st.DeliveryDone(r.ctx, r.child, initial); err != nil {
		t.Fatal(err)
	}
	steer := post(r.child, "Only adjust unmatched rows")
	post(r.child, "unread steer")
	if got := dispatch("active"); got.Turn != d.Turn || len(got.Inputs) != 2 {
		t.Fatalf("steer: %+v", got)
	}
	if err := r.st.DeliveryDone(r.ctx, r.child, steer); err != nil {
		t.Fatal(err)
	}
	if _, p := r.s.Post(r.ctx, caller, contract.PostRequest{Room: r.room, Text: "Published the audit trail"}); p != nil {
		t.Fatal(p)
	}
	path := "conversations/" + d.Conversation.Generation + "/pig.jsonl"
	data := fmt.Sprintf(`{"type":"message","message":{"role":"user","deliveryId":"%d","content":"rendered instructions"}}
{"type":"message","message":{"role":"assistant","content":[{"type":"thinking","thinking":"private reasoning"}]}}
{"type":"message","message":{"role":"toolResult","content":[{"type":"text","text":"raw shell output"}]}}
{"type":"compaction","summary":"July fiscal year. token=example1234567890","details":{"system":"obsolete instructions"}}
{"type":"compaction","summary":"partial record"}`, initial)
	if _, p := appendTranscript(r.s, r.ctx, caller, path, 0, data); p != nil {
		t.Fatal(p)
	}
	// The file can be ahead of SQLite after a crash.
	if err := os.WriteFile(filepath.Join(r.s.layout.Transcripts(r.room, r.child), path), []byte(data+"\n{\"type\":\"compaction\",\"summary\":\"beyond ack\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"conversations/before/pig.jsonl", "conversations/after-extra/pig.jsonl", "agents/other/after/pig.jsonl"} {
		if _, p := appendTranscript(r.s, r.ctx, caller, path, 0, "{\"type\":\"compaction\",\"summary\":\"wrong scope\"}\n"); p != nil {
			t.Fatal(p)
		}
	}
	if _, p := r.s.TurnOutput(r.ctx, caller, contract.TurnOutputRequest{Turn: d.Turn, Outcome: contract.TurnCompleted, Final: "Reconciled 41 rows. Package report next.", Unread: []contract.DeliverySeq{returned}}); p != nil {
		t.Fatal(p)
	}
	post(r.child, "still queued")
	post(r.lead, "other session")
	got, err := CompactRuntime(r.ctx, r.st, r.s.layout, r.child, "", d.Conversation, "Earlier: receipts in Euros")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Latest owner input: Only adjust unmatched rows", "March ledger", "Reconciled 41 rows", "Package report next", "Published the audit trail", "July fiscal year", "[masked]", "receipts in Euros", "ship the port", "the port is merged", "resolve remaining conflicts"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	for _, reject := range []string{"cleared", "offered but returned", "unread steer", "still queued", "other session", "instructions", "private reasoning", "shell output", "example123", "fixture_example", "partial record", "beyond ack", "wrong scope"} {
		if strings.Contains(strings.TrimPrefix(got, runtimeHeading), reject) {
			t.Errorf("leaked %q in %q", reject, got)
		}
	}
}

func TestCompactRuntimeScopesWorkflowHistory(t *testing.T) {
	r := newWF2Rig(t)
	r.agentWorkspace(r.child, "workspace", contract.HarnessPig)
	run := r.run(wf2Inbox).Run
	var current store.Conversation
	var key string
	previous := "prior finding " + strings.Repeat("x", 9000)
	for _, name := range []string{"reviewer", "reviewer-extra"} {
		started := r.nodeStart(run, name, contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
			req.Name = name
			req.Grant = &contract.Workflow2AgentGrant{Cwd: "/tmp/test"}
		})
		turn := contract.AgentTurn{ID: started.Agent, Run: run, Node: name, Name: name, Dir: "/tmp/test", Profile: contract.WorkflowProfile{Name: "fast"}, Tools: contract.AgentTools, Post: true, Persist: true}
		c, err := r.st.DispatchAgent(r.ctx, r.child, contract.AgentDispatchRequest{Workspace: "workspace", Turn: turn}, "gen", store.Admission{Profile: "fast"}, contract.HarnessPig, 0, r.now())
		if err != nil {
			t.Fatal(err)
		}
		path := "agents/" + turn.Key() + "/gen/pi.jsonl"
		if err := r.st.AgentFile(r.ctx, r.child, turn.ID, path, 0); err != nil {
			t.Fatal(err)
		}
		data := fmt.Sprintf(`{"type":"message","id":"input","message":{"role":"user","deliveryId":"0","content":"Old recovery\n\n%[2]s\n\n%[1]s assignment"}}
{"type":"message","id":"work","message":{"role":"assistant","content":[{"type":"thinking","thinking":"private notes"},{"type":"toolCall","name":"bash","id":"tool","arguments":{"command":"secret command"}}]}}
{"type":"message","id":"tool","message":{"role":"toolResult","toolCallId":"tool","content":[{"type":"text","text":"raw output"}]}}
{"type":"message","id":"answer","message":{"role":"assistant","content":[{"type":"text","text":"%[1]s finished"}]}}
`, name, previous)
		if _, p := appendTranscript(r.s, r.ctx, r.owner, path, 0, data); p != nil {
			t.Fatal(p)
		}
		if _, err := r.st.EndAgent(r.ctx, r.child, contract.AgentEndedRequest{ID: turn.ID, Outcome: contract.TurnCompleted}, r.now()); err != nil {
			t.Fatal(err)
		}
		r.nodeEnd(run, name, contract.Workflow2NodeDone, `"done"`)
		if name == "reviewer" {
			current, key = c, turn.Key()
		}
	}
	got, err := CompactRuntime(r.ctx, r.st, r.s.layout, r.child, key, current, previous)
	if err != nil || !strings.Contains(got, "reviewer assignment") || !strings.Contains(got, "reviewer finished") || !strings.Contains(got, "prior finding") {
		t.Fatalf("workflow history: %q %v", got, err)
	}
	for _, reject := range []string{"reviewer-extra", "Old recovery", "ship the port", "private notes", "secret command", "raw output"} {
		if strings.Contains(got, reject) {
			t.Errorf("leaked %q in %q", reject, got)
		}
	}
}

func TestRuntimeCompactionBackwardWindows(t *testing.T) {
	dir := t.TempDir()
	const summary = "{\"type\":\"compaction\",\"summary\":\"latest\"}\n"
	const old = "{\"type\":\"compaction\",\"summary\":\"outside range\"}\n"
	for _, tail := range []int{0, 2<<20 - len(old) - len(summary)/2, 5 << 20} {
		data := old + summary + strings.Repeat("x", tail) + "\n" + old
		if err := os.WriteFile(filepath.Join(dir, "pig.jsonl"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		// The newest record lacks its acknowledged newline. The previous
		// one can straddle a read boundary or precede an oversized line.
		got, err := runtimeCompaction(t.Context(), dir, "pig.jsonl", int64(len(old)), int64(len(data)-1))
		if err != nil || got != "latest" {
			t.Fatalf("tail %d: %q %v", tail, got, err)
		}
	}
}

func TestCompactRuntimeBudgets(t *testing.T) {
	large := strings.Repeat("🧾", 5000)
	n := runtimeNotes{request: "Latest input " + large + " last correction", result: "Verified " + large, goal: "Open work " + large, compact: "July " + large, recent: []string{large, large, large}}
	got, err := n.render(t.Context(), "Earlier "+large)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > 16<<10 || !utf8.ValidString(got) {
		t.Fatalf("invalid handoff, %d bytes", len(got))
	}
	for _, want := range []string{"Latest input", "last correction", "Verified", "Open work", "July", "Earlier "} {
		if !strings.Contains(got, want) {
			t.Errorf("lost %q", want)
		}
	}
}

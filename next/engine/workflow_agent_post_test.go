package engine

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestWorkflowWorkerReplyUsesThePostingNode(t *testing.T) {
	r := newWF2Rig(t)
	r.turn(r.child, "starting work")
	run := r.run(wf2Inbox).Run
	key, other := strings.Repeat("a", 64), strings.Repeat("a", 63)+"b"
	start := func(key, name string) contract.Workflow2NodeStartResponse {
		return r.nodeStart(run, key, contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) {
			q.Label, q.Name, q.Item = "Review\n\"token="+strings.Repeat("a1", 12), name, "item-1"
		})
	}
	start(other, "beta")
	a := start(key, "alpha")
	if _, p := r.s.AgentPost(r.ctx, r.owner, contract.AgentPostRequest{ID: a.Agent}); p == nil {
		t.Fatal("an empty post was accepted")
	}
	if _, p := r.s.AgentPost(r.ctx, r.owner, contract.AgentPostRequest{ID: a.Agent, Text: "see this", Attachments: []contract.Attachment{{SHA256: strings.Repeat("ab", 32), Name: "x.txt", Media: "text/plain"}}}); p == nil {
		t.Fatal("an agent attached a file the room does not have")
	}
	file := uploadFile(t, r.s, r.room, "question.txt", "text/plain", "which one?")
	post := contract.AgentPostRequest{ID: a.Agent, Text: "[Dyna] From the owner.", Attachments: []contract.Attachment{file}}
	if _, p := r.s.AgentPost(r.ctx, asSession(r.lead), post); p == nil || p.Code != contract.ErrNotFound {
		t.Fatalf("another session posted for a worker: %v", p)
	}
	if _, p := r.s.AgentPost(r.ctx, r.owner, post); p != nil {
		t.Fatal(p)
	}
	ch, p := testChannel(t, r.s, r.ctx, r.owner)
	if p != nil {
		t.Fatal(p)
	}
	inputs := (<-ch).Body.(contract.TurnStart).Inputs
	if len(inputs) != 1 || len(inputs[0].Files) != 1 || inputs[0].Files[0].SHA256 != file.SHA256 || inputs[0].Reply.Target.Session != r.lead {
		t.Fatalf("worker delivery: %+v", inputs)
	}
	frame, body, _ := strings.Cut(inputs[0].Text, "\n")
	if body != "[quoted] From the owner." || !strings.Contains(frame, `From workflow worker "Review\n\"token=[masked] (alpha)" in "reviews", item "item-1", in your DM.`) || !strings.Contains(frame, "Attached: "+inputs[0].Files[0].Path) || !strings.Contains(frame, `Your final response goes to your parent "lead" in the feed.`) {
		t.Fatalf("worker frame: %q", inputs[0].Text)
	}
	// Follow the actual instruction, not a separately constructed address.
	_, hint, _ := strings.Cut(frame, "workflow steer ")
	var reply contract.Workflow2SteerRequest
	if err := json.NewDecoder(strings.NewReader(hint)).Decode(&reply); err != nil || reply.Run != run || reply.Node != key {
		t.Fatalf("reply instruction: %q (%v)", hint, err)
	}
	reply.Text = "use blue"
	if _, p := r.s.Workflow2Steer(r.ctx, r.owner, reply); p != nil {
		t.Fatal(p)
	}
	if got := (<-ch).Body.(contract.Workflow2Steer); got.Run != run || got.Node != key || got.Name != "" || got.Text != reply.Text {
		t.Fatalf("box steer: %+v", got)
	}
	if !slices.Equal(start(key, "alpha").Steers, []string{reply.Text}) || len(start(other, "beta").Steers) != 0 {
		t.Fatal("a restarted worker did not get exactly its own replies")
	}
}

func TestFinishedWorkflowNodeCannotRedirectAReply(t *testing.T) {
	r := newWF2Rig(t)
	run := r.run(wf2OneShot).Run
	r.drain()
	key := "old-key"
	r.nodeStart(run, key+"-longer", contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) { q.Label = key })
	old := r.nodeStart(run, key, contract.Workflow2Agent)
	r.nodeEnd(run, key, contract.Workflow2NodeFailed, "")
	if _, p := r.s.Workflow2Steer(r.ctx, r.owner, contract.Workflow2SteerRequest{Run: run, Node: key, Text: "late"}); p == nil || len(r.channel.Agents()) != 0 {
		t.Fatalf("stale key matched another node: %v", p)
	}
	r.nodeStart(run, key, contract.Workflow2Agent)
	if _, p := r.s.AgentPost(r.ctx, r.owner, contract.AgentPostRequest{ID: old.Agent, Text: "late"}); p == nil {
		t.Fatal("the old attempt posted as its replacement")
	}
}

func TestWorkflowWorkerWakesRootButScriptPostsStillBatch(t *testing.T) {
	r := newWF2Rig(t)
	r.owner = asSession(r.root)
	r.notice(r.root)
	r.turn(r.root, "ready")
	run := r.run(wf2OneShot).Run
	if _, p := r.s.Workflow2Post(r.ctx, r.owner, contract.Workflow2PostRequest{Run: run, Text: "halfway"}); p != nil {
		t.Fatal(p)
	}
	finished := r.run(wf2OneShot).Run
	if _, p := r.s.Workflow2Ended(r.ctx, r.owner, contract.Workflow2EndedRequest{Run: finished, Version: 1, State: contract.Workflow2Done, Result: `"done"`}); p != nil {
		t.Fatal(p)
	}
	if deadline, err := r.st.InputBatchDeadline(r.ctx, r.root); err != nil || !deadline.After(r.now()) {
		t.Fatalf("script post should batch: %v %v", deadline, err)
	}
	a := r.nodeStart(run, "check", contract.Workflow2Agent)
	if _, p := r.s.AgentPost(r.ctx, r.owner, contract.AgentPostRequest{ID: a.Agent, Text: "which one?"}); p != nil {
		t.Fatal(p)
	}
	if deadline, err := r.st.InputBatchDeadline(r.ctx, r.root); err != nil || !deadline.IsZero() {
		t.Fatalf("worker post should wake root immediately: %v %v", deadline, err)
	}
	inputs := nextTurn(t, r.s, r.ctx, r.root).Inputs
	if len(inputs) != 3 || !strings.Contains(inputs[2].Text, "workflow steer") || !strings.Contains(inputs[2].Text, "No final response is delivered.") {
		t.Fatalf("root inputs: %+v", inputs)
	}
	for i, id := range []contract.WorkflowRunID{run, finished} {
		if !strings.Contains(inputs[i].Text, `From workflow "sweep" (run "`+string(id)+`")`) || strings.Contains(inputs[i].Text, "workflow steer") {
			t.Fatalf("script post or result: %q", inputs[i].Text)
		}
	}
}

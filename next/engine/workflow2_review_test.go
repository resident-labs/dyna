package engine

import (
	"fmt"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

// Review repro: a node left running by a box restart, whose key the restarted script never asks for again, holds the box after its item ends.
func TestReviewOrphanNodeHoldsIdleRun(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2Inbox)
	sent, problem := r.s.Workflow2Send(r.ctx, r.owner, contract.Workflow2SendRequest{Name: "reviews", Text: "one"})
	if problem != nil {
		t.Fatal(problem)
	}
	if _, problem := r.s.Workflow2Take(r.ctx, r.owner, contract.Workflow2TakeRequest{Run: started.Run, Max: 1}); problem != nil {
		t.Fatal(problem)
	}
	// Before the restart: key old. After it: the prompt differs, key new.
	r.nodeStart(started.Run, "old", contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) { q.Item = sent.Item })
	r.nodeStart(started.Run, "new", contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) { q.Item = sent.Item })
	r.nodeEnd(started.Run, "new", contract.Workflow2NodeDone, `"ok"`)
	if _, problem := r.s.Workflow2ItemEnd(r.ctx, r.owner, contract.Workflow2ItemEndRequest{Run: started.Run, Item: sent.Item, State: contract.Workflow2ItemDone}); problem != nil {
		t.Fatal(problem)
	}
	status := r.status(started.Run)
	held := r.held(r.child)
	t.Logf("state=%s running=%d held=%d", status.Run.State, status.Run.Running, held.Count(contract.ResponsibilityWorkflow))
	if status.Run.State != contract.Workflow2Idle || held.Count(contract.ResponsibilityWorkflow) != 0 {
		t.Errorf("orphan node keeps the run busy and the box held")
	}
}

// Review repro: retake is capped at max (<=100) and does not page, so taken items past it are never handed back.
func TestReviewRetakeCapped(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2Inbox)
	for i := range 150 {
		if _, problem := r.s.Workflow2Send(r.ctx, r.owner, contract.Workflow2SendRequest{Name: "reviews", Text: fmt.Sprint(i)}); problem != nil {
			t.Fatal(problem)
		}
	}
	for range 2 {
		if _, problem := r.s.Workflow2Take(r.ctx, r.owner, contract.Workflow2TakeRequest{Run: started.Run, Max: 100}); problem != nil {
			t.Fatal(problem)
		}
	}
	got, problem := r.s.Workflow2Take(r.ctx, r.owner, contract.Workflow2TakeRequest{Run: started.Run, Max: 100, Retake: true})
	if problem != nil {
		t.Fatal(problem)
	}
	again, _ := r.s.Workflow2Take(r.ctx, r.owner, contract.Workflow2TakeRequest{Run: started.Run, Max: 100, Retake: true})
	t.Logf("taken 150, retake gives %d, again first=%s", len(got.Items), again.Items[0].ID)
	if len(got.Items) != 150 {
		t.Errorf("retake hands back %d of 150 taken items", len(got.Items))
	}
}

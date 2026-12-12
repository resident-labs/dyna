package engine

import (
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

// At the switch the engine stops the v1 run still going, closing its crew session, and disables the v1 workflow subscription;
// root hears of each once, and nothing turns either back on.
func TestTheSwitchRetiresWorkflowsV1(t *testing.T) {
	w := setupWorkflow(t)
	started, _ := w.start(w.owner, workflowScript)
	sub := contract.Subscription{ID: "sub_v1", Scope: contract.ScopeRoom, Room: w.room, On: []contract.EventType{"notice.posted"}, Workflow: &contract.WorkflowSubscription{Script: workflowScript}}
	if err := w.store.AddSubscription(w.ctx, sub, w.now()); err != nil {
		t.Fatal(err)
	}
	before := pendingWakes(t, w.Service, w.ctx, w.root)
	for range 2 {
		if err := w.subscriptionPass(w.ctx, false); err != nil {
			t.Fatal(err)
		}
	}
	run, err := w.store.WorkflowRun(w.ctx, started.Run)
	if err != nil || run.State != contract.WorkflowStopped {
		t.Fatalf("v1 run: %s %v", run.State, err)
	}
	if session, err := w.store.Session(w.ctx, started.Session); err == nil && !session.Closing {
		t.Fatalf("the crew session %s is still open", started.Session)
	}
	if got := listed(t, w.Service, w.ctx, w.room, sub.ID); !got.Disabled {
		t.Fatalf("v1 subscription still enabled: %+v", got)
	}
	if got := pendingWakes(t, w.Service, w.ctx, w.root) - before; got != 2 {
		t.Fatalf("root was told %d times, want once for the run and once for the subscription", got)
	}
	var texts []string
	for _, notice := range eventsOf[contract.NoticePosted](t, w.Service, w.ctx, w.room) {
		texts = append(texts, notice.Text)
	}
	all := strings.Join(texts, "\n")
	if !strings.Contains(all, "Workflow run sweep ("+string(started.Run)+") was stopped: workflows v1 was removed. Its crew session "+string(started.Session)+" is closed") || !strings.Contains(all, "Workflow subscription sub_v1 (service sweep) is disabled") || !strings.Contains(all, "--inbox NAME") {
		t.Fatalf("notices:\n%s", all)
	}
	if _, problem := w.SubscriptionSetEnabled(w.ctx, w.owner, contract.SubscriptionSetEnabledRequest{ID: sub.ID, Enabled: true}); problem == nil || !strings.Contains(problem.Message, "went with v1") {
		t.Fatalf("enabling a v1 subscription: %v", problem)
	}
}

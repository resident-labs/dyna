package store

import (
	"context"

	"github.com/resident-labs/dyna/contract"
)

// What is left of workflows v1, which the engine stops since v2 replaced it. Removed with v1 in PR 7.

// RunningWorkflowsV1 lists the v1 runs still running, services included.
func (s *Store) RunningWorkflowsV1(ctx context.Context) ([]WorkflowRun, error) {
	return queryAll(ctx, s.Read(), scanWorkflow, "SELECT "+workflowColumns+" FROM workflow_runs WHERE state=?", contract.WorkflowRunning)
}

// EnabledWorkflowSubscriptionsV1 lists the v1 workflow subscriptions still enabled.
func (s *Store) EnabledWorkflowSubscriptionsV1(ctx context.Context) ([]contract.SubscriptionID, error) {
	return listIDs[contract.SubscriptionID](ctx, s.Read(), "SELECT s.id FROM subscriptions s JOIN workflow_subscriptions w ON w.sub=s.id WHERE s.enabled=1 ORDER BY s.id")
}

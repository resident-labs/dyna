package main

import (
	"context"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestLongFixture(t *testing.T) {
	turns := fixtureTurns()
	tools, posts, steers, failed, running := 0, 0, 0, 0, 0
	longFinal := false
	for _, turn := range turns {
		if turn.Ended == nil {
			running++
		}
		if turn.Outcome == contract.TurnFailed {
			failed++
		}
		for _, item := range turn.Items {
			if item.Kind == contract.TranscriptTool {
				tools++
			}
			if item.Kind == contract.TranscriptSteer {
				steers++
			}
			posts += len(item.Posts)
			longFinal = longFinal || strings.Contains(item.Text, "### Verification")
		}
	}
	if len(turns) < 12 || tools < 40 || posts < 3 || steers != 2 || failed != 1 || running != 1 || !longFinal {
		t.Fatalf("turns=%d tools=%d posts=%d steers=%d failed=%d running=%d long final=%v", len(turns), tools, posts, steers, failed, running, longFinal)
	}
}

func TestRunFixtures(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // advanceRuns stops at once, so the seeded state holds.
	seedRuns(ctx, "room_test", "ses_root", "ses_lead", "ses_review")
	list, problem := devService{}.Workflow2List(ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.Workflow2ListRequest{Room: "room_test"})
	if problem != nil {
		t.Fatal(problem.Message)
	}
	byName := map[string]contract.Workflow2Run{}
	for _, run := range list.Runs {
		byName[run.Name] = run
	}
	port, inbox := byName["engine-port"], byName["pr-review"]
	if nodes := port.Queued + port.Running + port.Done + port.Failed; nodes < 140 || port.State != contract.Workflow2Done {
		t.Fatalf("engine-port has %d nodes, state %s", nodes, port.State)
	}
	if !inbox.Inbox || inbox.Waiting == 0 || (inbox.State != contract.Workflow2Running && inbox.State != contract.Workflow2Idle) {
		t.Fatalf("pr-review: inbox %v, %d waiting, state %s", inbox.Inbox, inbox.Waiting, inbox.State)
	}
}

package store

import (
	"errors"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

func TestWorkflowEditComparesAndSwapsBeforeTheIdenticalScriptShortcut(t *testing.T) {
	s := responsibilityStore(t)
	ctx := t.Context()
	run, _, err := s.InsertWorkflow2Run(ctx, Workflow2Run{ID: "wf_1", Room: "r", Session: "s", Name: "test", Script: "one"}, &Workflow2Placement{Parent: "p"})
	if err != nil {
		t.Fatal(err)
	}
	edit := Workflow2Edit{Version: run.Version}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, _, err := s.ContinueWorkflow2Run(ctx, run.ID, "two", "", nil, false, &edit, &Workflow2Placement{Parent: "p"})
			results <- err
		}()
	}
	a, b := <-results, <-results
	if a != nil {
		a, b = b, a
	}
	if a != nil || !errors.Is(b, ErrWorkflow2Stale) {
		t.Fatalf("one edit must win and the other be stale: %v, %v", a, b)
	}
	if got, err := s.Workflow2Run(ctx, run.ID); err != nil || got.Version != 2 || got.Script != "two" {
		t.Fatalf("after concurrent edits: %+v, %v", got, err)
	}
}

func TestWorkflowEditNeverReopensWorkForAnUnavailableSession(t *testing.T) {
	s := responsibilityStore(t)
	ctx := t.Context()
	run, _, err := s.InsertWorkflow2Run(ctx, Workflow2Run{ID: "wf_1", Room: "r", Session: "s", Name: "test", Script: "one"}, &Workflow2Placement{Parent: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if ended, err := s.EndWorkflow2Run(ctx, run.ID, run.Version, contract.Workflow2Stopped, "", "", time.Unix(1000, 0)); err != nil || !ended {
		t.Fatalf("end: %t %v", ended, err)
	}
	for _, tc := range []struct {
		change string
		want   error
	}{
		{"UPDATE rooms SET state='deleting'", ErrRoomDeleting},
		{"UPDATE rooms SET state='open'; UPDATE sessions SET state='closing' WHERE id='s'", ErrSessionClosing},
		{"UPDATE sessions SET state='closed',closed_at=1 WHERE id='s'", ErrSessionClosing},
	} {
		if _, err := s.writer.Exec(tc.change); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.ContinueWorkflow2Run(ctx, run.ID, "two", "", nil, false, &Workflow2Edit{Version: 1, Restart: true}, &Workflow2Placement{Parent: "p"}); !errors.Is(err, tc.want) {
			t.Fatalf("after %s: %v, want %v", tc.change, err, tc.want)
		}
	}
	if got, err := s.Workflow2Run(ctx, run.ID); err != nil || got.Version != 1 || got.State != contract.Workflow2Stopped || got.Script != "one" {
		t.Fatalf("refused restart: %+v, %v", got, err)
	}
}

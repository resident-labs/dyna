package store

import (
	"errors"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestWorkflow2PlacementRechecksProofInsideBothWrites(t *testing.T) {
	for _, tc := range []struct {
		name, change string
		want         error
	}{
		{"task", addOperationTask, ErrTaskWorkflow},
		{"parent", "UPDATE sessions SET profile='other' WHERE id='s'", ErrAdmissionStale},
		{"activation", "INSERT OR REPLACE INTO provider_activation_seq(one,generation,revision) VALUES(1,1,1)", ErrAdmissionStale},
		{"hello", "UPDATE boxes SET harness='',state='stopped'; INSERT INTO box_workspaces(box,generation,conversations) VALUES('b','ws',1)", ErrWorkflow2Placement},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := responsibilityStore(t)
			ctx := t.Context()
			proof := &Workflow2Placement{Parent: "p"}
			first := Workflow2Run{ID: "wf_first", Session: "s", Room: "r", ClientID: "one", Script: "one", Name: "run", Inbox: true}
			if _, _, err := s.InsertWorkflow2Run(ctx, first, proof); err != nil {
				t.Fatal(err)
			}
			if _, err := s.writer.Exec(tc.change); err != nil {
				t.Fatal(err)
			}
			next := first
			next.ID, next.ClientID, next.Name = "wf_next", "two", "next"
			if _, _, err := s.InsertWorkflow2Run(ctx, next, proof); !errors.Is(err, tc.want) {
				t.Fatalf("insert: %v", err)
			}
			if _, _, err := s.ContinueWorkflow2Run(ctx, first.ID, "two", "", nil, true, nil, proof); !errors.Is(err, tc.want) {
				t.Fatalf("continue: %v", err)
			}
			if got, changed, err := s.InsertWorkflow2Run(ctx, first, proof); err != nil || changed || got.ID != first.ID || got.Version != 1 {
				t.Fatalf("repeat: %+v %v", got, err)
			}
			if got, changed, err := s.ContinueWorkflow2Run(ctx, first.ID, first.Script, "", nil, true, nil, proof); err != nil || changed || got.State != contract.Workflow2Idle || got.Version != 1 {
				t.Fatalf("same script: %+v %v", got, err)
			}
		})
	}
}

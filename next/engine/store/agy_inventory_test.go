package store

import (
	"database/sql"
	"testing"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

func TestAgyInventoryUsesPositivePlacementWitnessesNotEventContinuity(t *testing.T) {
	for _, gap := range []string{"missing host", "missing box", "deleted events"} {
		t.Run(gap, func(t *testing.T) {
			ctx := t.Context()
			s, err := Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err := s.AddHost(ctx, box.Host{Name: "one", SSH: "user@one", State: box.HostReady}); err != nil {
				t.Fatal(err)
			}
			snapshot, err := s.HostRegistrations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			body := contract.BoxChanged{Box: "box_1", Host: "one", To: contract.BoxReady}
			switch gap {
			case "missing host":
				body.Host = ""
			case "missing box":
				body.Box = ""
			}
			for _, id := range []contract.EventID{"1", "2"} {
				if err := s.RecordEvent(ctx, contract.Event{ID: id, Body: body}); err != nil {
					t.Fatal(err)
				}
			}
			if gap == "deleted events" {
				if err := s.Write(ctx, func(tx *sql.Tx) error { _, err := tx.Exec("DELETE FROM events WHERE id='1'"); return err }); err != nil {
					t.Fatal(err)
				}
			}
			got, err := s.AgyInventory(ctx)
			if gap == "deleted events" {
				target := got[snapshot.Registrations[0].ID]
				if err != nil || len(target) != 1 || target[0] != "box_1" {
					t.Fatal(got, err)
				}
			} else if err == nil {
				t.Fatal("accepted an unidentifiable placement")
			}
		})
	}
}

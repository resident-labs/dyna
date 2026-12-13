package store

import (
	"database/sql"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestAgyInventoryRefusesIncompleteHistory(t *testing.T) {
	for _, gap := range []string{"missing host", "missing box", "deleted events"} {
		t.Run(gap, func(t *testing.T) {
			ctx := t.Context()
			s, err := Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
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
			if _, err := s.AgyInventory(ctx); err == nil {
				t.Fatal("incomplete inventory accepted")
			}
		})
	}
}

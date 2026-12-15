package store

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

func TestRoomDeleteEventReferenceLookups(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	err = s.Write(context.Background(), func(tx *sql.Tx) error {
		checked := false
		for _, stmt := range deleteRoom {
			switch {
			case strings.HasPrefix(stmt, "CREATE INDEX "), strings.HasPrefix(stmt, "DROP INDEX "):
				if _, err := tx.Exec(stmt); err != nil {
					return err
				}
			case strings.HasPrefix(stmt, "DELETE FROM events "):
				rows, err := tx.Query("EXPLAIN QUERY PLAN "+stmt, "room_test")
				if err != nil {
					return err
				}
				var plan string
				for rows.Next() {
					var id, parent, unused int
					var detail string
					if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
						rows.Close()
						return err
					}
					plan += detail + "\n"
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return err
				}
				for _, child := range []string{"deliveries", "event_files"} {
					if !strings.Contains(plan, "SEARCH "+child+" ") || strings.Contains(plan, "SCAN "+child+" ") {
						t.Errorf("unindexed reference check for %s:\n%s", child, plan)
					}
				}
				checked = true
			}
		}
		if !checked {
			t.Error("missing event delete")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := compareSchema(s.Read()); err != nil {
		t.Fatal(err)
	}
}

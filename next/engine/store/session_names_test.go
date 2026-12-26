package store

import (
	"context"
	"database/sql"
	"testing"

	"github.com/resident-labs/dyna/room"
)

func TestTheNameFreeTheLongestComesBackFirst(t *testing.T) {
	ctx := context.Background()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pick := func(want string) {
		t.Helper()
		if err := s.Write(ctx, func(tx *sql.Tx) error {
			got, err := freeName(ctx, tx, "r")
			if err == nil && got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Every name but the last was used, and each was freed later than the one before it. The first is in use again.
	last := len(room.FirstNames) - 1
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('r','r',0,0,0)"); err != nil {
			return err
		}
		for i, name := range room.FirstNames[:last] {
			if _, err := tx.Exec("INSERT INTO sessions(id,room,name,profile,state,goal,created_at,closed_at) VALUES(?,'r',?,'p','closed','',0,?)", name, name, i+1); err != nil {
				return err
			}
		}
		_, err := tx.Exec("INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('open','r',?,'p','open','',0)", room.FirstNames[0])
		return err
	}); err != nil {
		t.Fatal(err)
	}
	pick(room.FirstNames[last])
	if _, err := s.writer.Exec("INSERT INTO sessions(id,room,name,profile,state,goal,created_at,closed_at) VALUES('last','r',?,'p','closed','',0,99999)", room.FirstNames[last]); err != nil {
		t.Fatal(err)
	}
	pick(room.FirstNames[1])
}

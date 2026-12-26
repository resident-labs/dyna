package engine

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestContextRootContacts(t *testing.T) {
	r := newGrantRig(t)
	ctx := t.Context()
	var names, fullNames []string
	profile := strings.Repeat("p", 40)
	if err := r.s.store.Write(ctx, func(tx *sql.Tx) error {
		for i := range 25 {
			room := fmt.Sprintf("room-%02d-%s", i, strings.Repeat("r", 56))
			if _, err := tx.ExecContext(ctx, `INSERT INTO rooms(id,name,created_at,cpus,mem_bytes,state) VALUES(?,?,?,1,1,?)`, room, room, i, "open"); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES(?,?,'root',?,'open','secret goal',?)`, room, room, profile, i); err != nil {
				return err
			}
			if i < 23 {
				fullNames = append(fullNames, fmt.Sprintf("%s:root (%s)", room, profile))
			}
			if i < 20 {
				names = append(names, fmt.Sprintf("%s:root (%s)", room, profile))
			}
			if i == 23 {
				if _, err := tx.ExecContext(ctx, `UPDATE sessions SET closed_at=1 WHERE id=?`, room); err != nil {
					return err
				}
			}
			if i == 24 {
				if _, err := tx.ExecContext(ctx, `UPDATE rooms SET state='deleting' WHERE id=?`, room); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	names = append(names, "and 3 more (context show dyna_contacts)")
	want := "you: test\nsiblings: " + strings.Join(names, ", ")
	for _, section := range []contract.ContextSectionKey{"", contract.ContextContacts} {
		res, problem := r.s.ContextSnapshot(ctx, r.root, contract.ContextSnapshotRequest{Section: section})
		if problem != nil {
			t.Fatal(problem)
		}
		var got string
		for _, sec := range res.Sections {
			if sec.Key == contract.ContextContacts {
				got = sec.Text
			}
		}
		if section == contract.ContextContacts {
			want = "you: test\nsiblings: " + strings.Join(fullNames, ", ")
		}
		if got != want {
			t.Fatalf("root contacts = %q, want %q", got, want)
		}
	}
	// Other rooms' contacts are only exposed to roots, not their workers.
	res, problem := r.s.ContextSnapshot(ctx, r.worker, contract.ContextSnapshotRequest{Section: contract.ContextContacts})
	if problem != nil || len(res.Sections) != 1 || res.Sections[0].Text != "you: test\nparent: "+r.parentName(t)+" (test)" {
		t.Fatalf("worker contacts = %+v, %v", res, problem)
	}
}

// What a room wants reaches every other root whole, ahead of the siblings, and its own root in dyna_room.
func TestRoomWants(t *testing.T) {
	r := newGrantRig(t)
	ctx := t.Context()
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	if err := r.s.store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO rooms(id,name,created_at,cpus,mem_bytes,state) VALUES('tools','tools',1,1,1,'open')`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('tools-root','tools','root','test','open','',1)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	show := func(caller contract.Principal, section contract.ContextSectionKey) string {
		t.Helper()
		res, problem := r.s.ContextSnapshot(ctx, caller, contract.ContextSnapshotRequest{Section: section})
		if problem != nil {
			t.Fatal(problem)
		}
		if len(res.Sections) == 0 {
			return ""
		}
		return res.Sections[0].Text
	}
	setRoom := func(caller contract.Principal, room contract.RoomID, wants string) *contract.Error {
		_, problem := r.s.RoomSet(ctx, caller, contract.RoomSetRequest{Room: room, Wants: &wants})
		return problem
	}
	set := func(caller contract.Principal, wants string) *contract.Error { return setRoom(caller, "tools", wants) }
	if problem := set(owner, " complaints about\nthe tools "); problem != nil {
		t.Fatal(problem)
	}
	if got, want := show(r.root, contract.ContextContacts), "you: test\ntools:root wants: complaints about the tools\nsiblings: tools:root (test)"; got != want {
		t.Fatalf("contacts = %q, want %q", got, want)
	}
	if got := show(r.worker, contract.ContextContacts); strings.Contains(got, "wants") {
		t.Fatalf("worker contacts = %q", got)
	}
	session, err := r.s.store.Session(ctx, r.root.Session)
	if err != nil {
		t.Fatal(err)
	}
	if problem := setRoom(owner, session.Room, "bug reports"); problem != nil {
		t.Fatal(problem)
	}
	if got := show(r.root, contract.ContextRoom); !strings.Contains(got, "asked to send you: bug reports") {
		t.Fatalf("own room = %q", got)
	}
	if problem := set(owner, strings.Repeat("x", 201)); problem == nil {
		t.Fatal("a text over 200 characters was accepted")
	}
	if problem := set(r.root, "everything"); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("a session changed it: %v", problem)
	}
	if problem := set(owner, ""); problem != nil {
		t.Fatal(problem)
	}
	if got := show(r.root, contract.ContextContacts); strings.Contains(got, "wants") {
		t.Fatalf("cleared contacts = %q", got)
	}
}

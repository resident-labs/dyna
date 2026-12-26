package lifecycle

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

func TestUpgradeRetainsHeldRemovalsAndFinishesClose(t *testing.T) {
	const history = "workspace held: historical Antigravity state requires owner attention before removal"
	const mounts = "legacy agy mounts held: owner must preserve the workspace and retire the stopped container before retrying"
	for _, mode := range []string{"discard", "later-error", "abandoned", "prior-host", "orphan", "resumed", "closed-again", "unrelated"} {
		t.Run(mode, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			boxes := &closeBoxes{}
			st, r, now, view := newClosingRigAt(t, dir, contract.BoxClosing, boxes)
			if err := st.Write(ctx, func(tx *sql.Tx) error {
				_, err := tx.Exec(`ALTER TABLE agents DROP COLUMN result;
 ALTER TABLE agents DROP COLUMN dispatch_digest;
 ALTER TABLE provider_activations DROP COLUMN quota_room;
 ALTER TABLE agy_limits DROP COLUMN notice_sent;
 ALTER TABLE agy_limits DROP COLUMN notice_room;
 ALTER TABLE agy_limits DROP COLUMN last_denial;
 ALTER TABLE agy_limits DROP COLUMN denied_at;
 ALTER TABLE conversation_receipts DROP COLUMN confirmed_turn;
 ALTER TABLE deliveries DROP COLUMN runtime_retry;
 ALTER TABLE rooms DROP COLUMN wants; ALTER TABLE sessions DROP COLUMN old_name; DROP TABLE todos; ALTER TABLE sessions DROP COLUMN soul; DROP TABLE vote_answers; DROP TABLE votes;
 UPDATE meta SET value='159' WHERE key='schema_version';
 UPDATE hosts SET state='unreachable',ssh='remote@h';
 UPDATE boxes SET slice='held-slice';
 INSERT INTO hosts(name,ssh,state,cpus,mem_bytes,disk_bytes,checked_at) VALUES('other','remote@other','unreachable',1,1,1,0);
 INSERT INTO room_leftovers(host,room,box,slice) VALUES('other','r','b','other-slice'),('h','r','unrelated','untouched')`)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			retry := func(id contract.EventID, host contract.HostName, reason string) {
				t.Helper()
				event := contract.Event{ID: id, Room: "r", Time: *now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.BoxChanged{Box: "b", Session: "s", Host: host, From: contract.BoxClosing, To: contract.BoxClosing, Reason: reason}}
				if err := st.SetCloseRetry(ctx, "b", store.WantClose, now.Add(10*time.Minute), reason, event); err != nil {
					t.Fatal(err)
				}
			}
			held := contract.HostName("h")
			switch mode {
			case "discard":
				// A persisted reason alone must suffice, even without the old event.
				if err := st.Write(ctx, func(tx *sql.Tx) error {
					_, err := tx.Exec(`UPDATE boxes SET reason=?,want='discard'`, history)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			case "later-error":
				retry("confirmed", held, mounts)
				retry("transient", held, "ssh failed")
			case "abandoned":
				retry("confirmed", held, history)
				b, err := st.Box(ctx, "b")
				if err != nil {
					t.Fatal(err)
				}
				if err := st.AbandonBox(ctx, b, contract.Event{ID: "offline", Room: "r", Time: *now, From: contract.Principal{Kind: contract.PrincipalEngine}}); err != nil {
					t.Fatal(err)
				}
			case "prior-host":
				held = "other"
				retry("confirmed", held, mounts)
				retry("transient", "h", "ssh failed")
			case "orphan":
				retry("confirmed", held, history)
				if err := st.Write(ctx, func(tx *sql.Tx) error {
					_, err := tx.Exec(`INSERT INTO room_leftovers(host,room,box,slice) VALUES('h','r','b','held-slice'); DELETE FROM boxes WHERE id='b'`)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			case "resumed", "closed-again":
				retry("confirmed", held, history)
				if err := st.Write(ctx, func(tx *sql.Tx) error {
					if _, err := tx.Exec(`UPDATE boxes SET state='stopped',want='stop',reason=''`); err != nil {
						return err
					}
					_, err := st.AppendEvent(tx, contract.Event{ID: "reuse", Room: "r", Time: *now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.BoxChanged{Box: "b", Session: "s", Host: held, To: contract.BoxStopped}})
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if mode == "closed-again" {
					if err := st.Write(ctx, func(tx *sql.Tx) error {
						_, err := tx.Exec(`UPDATE boxes SET state='closing',want='close'`)
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
			case "unrelated":
				retry("transient", held, "ssh failed")
			}
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			st, err := store.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			var count int
			if err := st.Read().QueryRow(`SELECT count(*) FROM retained_boxes`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if mode == "resumed" || mode == "closed-again" || mode == "unrelated" {
				b, err := st.Box(ctx, "b")
				if err != nil || b.Host != "h" || count != 0 {
					t.Fatalf("unrelated work changed: %+v %d %v", b, count, err)
				}
				return
			}
			var slice string
			if err := st.Read().QueryRow(`SELECT b.slice FROM retained_boxes b JOIN host_registrations r ON r.id=b.registration AND r.host=b.host AND r.closed_at=0 WHERE b.host=? AND b.box='b' AND b.room='r' AND b.session='s' AND b.replacement=''`, held).Scan(&slice); err != nil || count != 1 {
				t.Fatalf("retained %d allocations: %v", count, err)
			}
			if err := st.CheckBoxAccess(ctx, held, "b"); !errors.Is(err, box.ErrRetained) {
				t.Fatalf("held box accessible: %v", err)
			}
			if removed, err := st.RemoveBoxVolumes(ctx, "b", held, func(context.Context) error { t.Fatal("removed retained volume"); return nil }); err != nil || removed {
				t.Fatalf("held removal %v %v", removed, err)
			}
			if mode == "orphan" {
				if debts, err := st.BoxLeftovers(ctx, "b"); err != nil || len(debts) != 1 || debts[0].Host != "other" {
					t.Fatalf("orphan debt: %+v %v", debts, err)
				}
				return
			}
			r = New(st, boxes, view, nil, r.event, r.now)
			r.SetRoomHosts(&retainedDebtHosts{st: st})
			closingPass(t, st, r)
			b, state := closingPass(t, st, r)
			if b.State != contract.BoxDeleted || state != "closed" || boxes.removes != 0 {
				t.Fatalf("offline close: %+v %s removals=%d", b, state, boxes.removes)
			}
			other, wantSlice := contract.HostName("other"), "held-slice"
			if mode == "prior-host" {
				other, wantSlice = "h", "other-slice"
			} else if b.Host != "" {
				t.Fatalf("live host claim: %+v", b)
			}
			debts, err := st.BoxLeftovers(ctx, "b")
			if err != nil || len(debts) != 1 || debts[0].Host != other || slice != wantSlice {
				t.Fatalf("slice=%q debts=%+v %v", slice, debts, err)
			}
			if debts, err := st.BoxLeftovers(ctx, "unrelated"); err != nil || len(debts) != 1 || debts[0].Slice != "untouched" {
				t.Fatalf("unrelated debt: %+v %v", debts, err)
			}
			if removed, err := st.RemoveBoxVolumes(ctx, "b", other, func(context.Context) error { return nil }); err != nil || !removed {
				t.Fatalf("other host cleanup blocked: %v %v", removed, err)
			}
		})
	}
}

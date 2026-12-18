package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

func TestRuntimeUpgradeFromSchemaFloor(t *testing.T) {
	ctx := t.Context()
	l := box.Layout{Data: floorStore(t, nil)}
	if err := CheckRuntimeMajor(ctx, l, RuntimeMajor); err != nil {
		t.Fatal(err)
	}
	s, err := OpenForEngine(ctx, l.Data, RuntimeMajor, "candidate")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var version, major int
	if err := s.Read().QueryRow(`SELECT (SELECT value FROM meta WHERE key='schema_version'),(SELECT value FROM meta WHERE key='runtime_major')`).Scan(&version, &major); err != nil || version != schemaVersion || major != RuntimeMajor {
		t.Fatalf("schema %d major %d: %v", version, major, err)
	}
}

func TestRuntimeUpgradeRefusesUnsupportedSourceBeforeMigration(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name          string
		version       int
		setup, reason string
	}{
		{"below floor", floorVersion - 1, "", floorCommit},
		{"missing activation table", 146, "", "provider_activations"},
		{"old provisioned store", 152, `CREATE TABLE provider_activations (provider TEXT); INSERT INTO provider_activations VALUES ('previous')`, "schema 161"},
		{"newer schema", schemaVersion + 1, "", "unsupported schema version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := box.Layout{Data: floorStore(t, func(db *sql.DB) {
				if _, err := db.Exec(`UPDATE meta SET value=? WHERE key='schema_version'`, tc.version); err != nil {
					t.Fatal(err)
				}
				if tc.setup != "" {
					if _, err := db.Exec(tc.setup); err != nil {
						t.Fatal(err)
					}
				}
			})}
			check := func(err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), tc.reason) {
					t.Fatalf("want %s, got %v", tc.reason, err)
				}
				var e *Error
				if tc.version < floorVersion && (!errors.As(err, &e) || e.Code != StoreTooOld) {
					t.Fatalf("not StoreTooOld: %v", err)
				}
			}
			check(CheckRuntimeMajor(ctx, l, RuntimeMajor))
			if tc.setup != "" {
				_, err := PreviewRuntimeUpgrade(ctx, l.Data, RuntimeMajor)
				check(err)
			}
			s, err := OpenForEngine(ctx, l.Data, RuntimeMajor, "candidate")
			if s != nil {
				s.Close()
			}
			check(err)
			db, err := sql.Open("sqlite", l.Store())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var version, published int
			if err := db.QueryRow(`SELECT (SELECT value FROM meta WHERE key='schema_version'),(SELECT count(*) FROM meta WHERE key='runtime_major')`).Scan(&version, &published); err != nil || version != tc.version || published != 0 {
				t.Fatalf("changed source: %d %d %v", version, published, err)
			}
		})
	}
}

func TestRuntimeUpgradePrecedesMigration(t *testing.T) {
	for _, failure := range []string{"wrong artifact", "stale process", "migration interrupted"} {
		t.Run(failure, func(t *testing.T) {
			r := newHandoffRig(t)
			ctx := t.Context()
			l := box.Layout{Data: filepath.Dir(r.s.lock.Name())}
			r.s.activateForTurn(t, contract.ProviderAgy, "same", r.now)
			if _, err := r.s.RecordEngineStart(ctx, "old", r.now); err != nil {
				t.Fatal(err)
			}
			if _, err := r.s.writer.Exec(dropAfter163 + `DROP TABLE runtime_checkpoints;UPDATE meta SET value='161' WHERE key='schema_version';UPDATE rooms SET paused_at=1`); err != nil {
				t.Fatal(err)
			}
			p, err := PreviewRuntimeUpgrade(ctx, l.Data, 1)
			if err != nil {
				t.Fatal(err)
			}
			ticket, err := p.BootstrapTicket("candidate")
			if err != nil {
				t.Fatal(err)
			}
			if err := r.s.RecordEngineStop(ctx, r.now); err != nil {
				t.Fatal(err)
			}
			if err := r.s.Close(); err != nil {
				t.Fatal(err)
			}
			if err := PrepareRuntimeUpgrade(ctx, l, ticket, nil); err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", l.Store())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			artifact := "candidate"
			switch failure {
			case "stale process":
				if _, err := db.Exec(`UPDATE meta SET value=json_set(value,'$.started_at',1) WHERE key='engine_state'`); err != nil {
					t.Fatal(err)
				}
			case "wrong artifact":
				artifact = "wrong"
			case "migration interrupted":
				// Force schema migration itself to fail, after commitment.
				if _, err := db.Exec(`CREATE INDEX runtime_checkpoints ON sessions(id)`); err != nil {
					t.Fatal(err)
				}
			}
			if s, err := OpenForEngine(ctx, l.Data, 1, artifact); err == nil {
				s.Close()
				t.Fatal("unexpected open")
			}
			var version int
			var committed bool
			if err := db.QueryRow(`SELECT (SELECT value FROM meta WHERE key='schema_version'),json_extract(value,'$.Started') FROM meta WHERE key='runtime_upgrade'`).Scan(&version, &committed); err != nil {
				t.Fatal(err)
			}
			if version != 161 || committed != (failure == "migration interrupted") {
				t.Fatalf("schema %d committed %v", version, committed)
			}
			if failure == "stale process" {
				// A pre-rename abort can have let the old binary restart on 161.
				// Its stale preparation must not block a new quiet window.
				if _, err := db.Exec(`UPDATE meta SET value=json_remove(value,'$.stopped_at') WHERE key='engine_state'`); err != nil {
					t.Fatal(err)
				}
				again, err := PreviewRuntimeUpgrade(ctx, l.Data, 1)
				if err != nil {
					t.Fatal(err)
				}
				retry, err := again.BootstrapTicket("retry")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(`UPDATE meta SET value=json_set(value,'$.stopped_at',2) WHERE key='engine_state'`); err != nil {
					t.Fatal(err)
				}
				if err := PrepareRuntimeUpgrade(ctx, l, retry, nil); err != nil {
					t.Fatal(err)
				}
				s, err := OpenForEngine(ctx, l.Data, 1, "retry")
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
			}
			if committed {
				if _, err := db.Exec(`DROP INDEX runtime_checkpoints`); err != nil {
					t.Fatal(err)
				}
				s, err := OpenForEngine(ctx, l.Data, 1, artifact)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if old, err := s.RuntimeUpgradeSources(ctx, 1, artifact); err != nil || len(old) != 1 {
					t.Fatalf("sources %v: %v", old, err)
				}
			}
		})
	}
}

func TestRuntimeUpgradeNeedsUnpausedSmokeRoom(t *testing.T) {
	r := newHandoffRig(t)
	ctx := t.Context()
	r.s.activateForTurn(t, contract.ProviderOpenAI, "acct", r.now)
	if _, err := r.s.RecordEngineStart(ctx, "v1", r.now); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.writer.Exec(`INSERT INTO meta(key,value) VALUES('runtime_major','1'); UPDATE rooms SET paused_at=123`); err != nil {
		t.Fatal(err)
	}
	p, err := PreviewRuntimeUpgrade(ctx, filepath.Dir(r.s.lock.Name()), 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Check(); err == nil || !strings.Contains(err.Error(), "unpaused room") {
		t.Fatalf("preview: %v", err)
	}
	if _, err := r.s.FenceRuntimeUpgrade(ctx, 2, "candidate"); err == nil || !strings.Contains(err.Error(), "unpaused room") {
		t.Fatalf("fence: %v", err)
	}
	var paused int
	if err := r.s.Read().QueryRow(`SELECT paused_at FROM rooms WHERE id='r'`).Scan(&paused); err != nil || paused != 123 {
		t.Fatalf("original pause: %d %v", paused, err)
	}
}

func TestRuntimeUpgradeFenceKeepsRealInput(t *testing.T) {
	r := newHandoffRig(t)
	ctx := t.Context()
	r.computeHello("workspace")
	l := box.Layout{Data: filepath.Dir(r.s.lock.Name())}
	b := ConversationBinding{Model: contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "model"}, Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "acct", r.now)}
	if _, err := r.s.RecordEngineStart(ctx, "source", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.writer.Exec(`INSERT INTO meta(key,value) VALUES('runtime_major','1')`); err != nil {
		t.Fatal(err)
	}
	r.owner("done")
	r.dispatch("first", b, false)
	if _, err := r.s.FenceRuntimeUpgrade(ctx, 2, "target"); err == nil {
		t.Fatal("fenced an active turn")
	}
	r.end("first", contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
	r.owner("pending")
	r.s.SetTerminals(func(contract.SessionID) bool { return true })
	if _, err := r.s.FenceRuntimeUpgrade(ctx, 2, "target"); err == nil {
		t.Fatal("ignored terminal")
	}
	r.s.SetTerminals(func(contract.SessionID) bool { return false })
	ticket, err := r.s.FenceRuntimeUpgrade(ctx, 2, "target")
	if err != nil {
		t.Fatal(err)
	}
	if d, err := r.s.DispatchConversation(ctx, "s", "must-not-start", contract.Event{}, false, false, r.plan(b, "")); err != nil || d.Turn != "" {
		t.Fatalf("fence took work: %+v: %v", d, err)
	}
	if err := r.s.WakeTerminal(ctx, "b"); !errors.Is(err, ErrRefreshBusy) {
		t.Fatal(err)
	}
	if _, _, err := r.s.InsertWorkflow2Run(ctx, Workflow2Run{}, nil); !errors.Is(err, ErrRefreshBusy) {
		t.Fatal(err)
	}
	if err := r.s.RecordEngineStop(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Close(); err != nil {
		t.Fatal(err)
	}
	compact := func(_ context.Context, _ *Store, _ box.Layout, id contract.SessionID, agent string, c Conversation, previous string) (string, error) {
		if id != "s" || agent != "" || c.Generation != "first" || previous != "" {
			t.Fatal("wrong scope")
		}
		return "history", nil
	}
	if err := PrepareRuntimeUpgrade(ctx, l, ticket, compact); err != nil {
		t.Fatal(err)
	}
	s, err := OpenForEngine(ctx, l.Data, 2, "target")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r.s = s
	b.Activation = s.activateForTurn(t, b.Activation.Provider, b.Activation.Account, r.now)
	if err := s.FinishRuntimeUpgrade(ctx, 2, "target", func(context.Context, private.Activation) error { return nil }); err != nil {
		t.Fatal(err)
	}
	c, inputs := r.dispatch("next", b, false)
	if len(inputs) != 1 || c.Generation != "next" || c.Summary != "history" {
		t.Fatalf("first new turn: %+v %v", c, inputs)
	}
	r.end("next", contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
	r.owner("third")
	c, inputs = r.dispatch("third", b, false)
	if len(inputs) != 1 || c.Generation != "next" || c.Summary != "" {
		t.Fatalf("duplicate: %+v %v", c, inputs)
	}
}

func TestRuntimeUpgradeFencesWorkflowTakeAndKeepsArrival(t *testing.T) {
	r := newHandoffRig(t)
	ctx := t.Context()
	r.s.activateForTurn(t, contract.ProviderOpenAI, "acct", r.now)
	if _, err := r.s.RecordEngineStart(ctx, "v1", r.now); err != nil {
		t.Fatal(err)
	}
	snap, err := r.s.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := r.s.InsertWorkflow2Run(ctx, Workflow2Run{ID: "run", Room: "r", Session: "s", Name: "inbox", Inbox: true, Started: r.now}, &Workflow2Placement{Parent: "p", Revision: snap.Revision})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := PreviewRuntimeUpgrade(ctx, filepath.Dir(r.s.lock.Name()), 1)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Check() == nil {
		t.Fatal("bootstrap admitted idle workflow")
	}
	if _, err := r.s.writer.Exec(`INSERT INTO meta(key,value) VALUES('runtime_major','1')`); err != nil {
		t.Fatal(err)
	}
	ticket, err := r.s.FenceRuntimeUpgrade(ctx, 2, "candidate")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.AddWorkflow2Item(ctx, Workflow2NewItem{ID: "item", Room: "r", Name: "inbox", Text: "pending", At: r.now}); err != nil {
		t.Fatal(err)
	}
	if items, _, err := r.s.TakeWorkflow2Items(ctx, run, 1, false, r.now); err != nil || len(items) != 0 {
		t.Fatalf("took during fence: %+v %v", items, err)
	}
	if err := r.s.ReleaseRuntimeFence(ctx, ticket.ID); err != nil {
		t.Fatal(err)
	}
	if items, _, err := r.s.TakeWorkflow2Items(ctx, run, 1, false, r.now); err != nil || len(items) != 1 || items[0].ID != "item" {
		t.Fatalf("arrival lost: %+v %v", items, err)
	}
}

func TestRuntimeUpgradeCheckpointRequiresExactAgentAndProfile(t *testing.T) {
	r := newHandoffRig(t)
	ctx := t.Context()
	prev := Conversation{ConversationBinding: ConversationBinding{Harness: contract.HarnessPig, Model: contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "m"}, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)}}
	prev.Generation = "old"
	next := prev
	next.Generation = "new"
	next.Activation.Generation++
	if err := r.s.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO runtime_checkpoints VALUES('s','wf-a','old','profile',?,'private')`, next.Activation.Generation); err != nil {
			return err
		}
		for _, tc := range []struct{ key, profile, account, model, want string }{
			{"wf-b", "profile", "a", "m", ""}, {"wf-a", "other", "a", "m", ""}, {"wf-a", "profile", "b", "m", ""}, {"wf-a", "profile", "a", "other", ""}, {"wf-a", "profile", "a", "m", "private"}, {"wf-a", "profile", "a", "m", ""},
		} {
			n := next
			n.Activation.Account = contract.AccountID(tc.account)
			n.Model.ID = tc.model
			got, err := claimRuntimeCheckpoint(ctx, tx, "s", tc.key, contract.ProfileName(tc.profile), prev, n)
			if err != nil {
				return err
			}
			if got != tc.want {
				t.Errorf("%+v got %q", tc, got)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

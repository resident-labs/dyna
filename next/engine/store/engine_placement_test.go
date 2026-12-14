package store

import (
	"database/sql"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

func TestEnginePlacementRechecksTheAllocationTransaction(t *testing.T) {
	for scenario, mutation := range map[string]string{
		"verified, no provider": "",
		"published":             "",
		"transport revoked":     "",
		"role unknown":          `UPDATE hosts SET engine_host=NULL WHERE name='one'`,
		"lost role":             `UPDATE hosts SET engine_host=0 WHERE name='one'`,
		"alias":                 `UPDATE hosts SET engine_host=1 WHERE name='two'`,
		"unidentified peer":     `UPDATE hosts SET engine_host=NULL WHERE name='two'`,
		"destination ABA":       `UPDATE hosts SET ssh='other' WHERE name='one'; UPDATE hosts SET ssh='ssh://one' WHERE name='one'`,
		"ledger":                `INSERT INTO host_registrations(host,ssh,origin,closed_at) VALUES('former','former','live',1)`,
		"cutover unverified":    `UPDATE agy_cutover SET state='held'`,
		"activation revision":   `UPDATE provider_activation_seq SET revision=revision+1`,
		"activation":            `UPDATE provider_activations SET live_generation=2 WHERE provider='agy'`,
		"retention":             `INSERT INTO retained_boxes(host,registration,box,room,session,slice,replacement,retired_at) VALUES('one',1,'old','r','s','','new',1)`,
	} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			s := agyStore(t, "one", "two")
			if _, err := begin(ctx, s, clean); err != nil {
				t.Fatal(err)
			}
			if err := s.SetEngineHost(ctx, 1, true); err != nil {
				t.Fatal(err)
			}
			if name, err := s.PlacementEngine(ctx); err != nil || name != "" {
				t.Fatalf("before verification: %s %v", name, err)
			}
			if scenario == "activation" || scenario == "published" {
				publishAgy(t, s)
			} else if _, err := s.writer.Exec("UPDATE agy_cutover SET state='verified'"); err != nil {
				t.Fatal(err)
			}
			name, err := s.PlacementEngine(ctx)
			if err != nil || name != "one" {
				t.Fatalf("candidate: %s %v", name, err)
			}
			if ok, err := s.CheckRunnerPlacement(ctx, name); err != nil || ok {
				t.Fatalf("claimed engine without an observation: %t %v", ok, err)
			}
			if ok, err := s.CheckRunnerPlacement(ctx, "two"); err != nil || !ok {
				t.Fatalf("remote candidate: %t %v", ok, err)
			}
			a, _, err := s.AgyAdmission(ctx, name, false)
			if err != nil {
				t.Fatal(err)
			}
			w, err := s.AgyReproof(ctx, a)
			if err != nil {
				t.Fatal(err)
			}
			current := true
			p := &EnginePlacement{Host: name, Admission: a, Witness: w, Current: func() bool { return current }}
			if ok, err := s.CheckEnginePlacement(ctx, p); err != nil || !ok {
				t.Fatalf("before: %t %v", ok, err)
			}
			if err := s.Write(ctx, func(tx *sql.Tx) error {
				if mutation != "" {
					if _, err := tx.ExecContext(ctx, mutation); err != nil {
						return err
					}
				}
				current = scenario != "transport revoked"
				ok, err := permitsPlacement(ctx, tx, name, p)
				if ok != (mutation == "" && current) {
					t.Errorf("allowed %t: %v", ok, err)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestEnginePlacementRejectsWakesWithoutProof(t *testing.T) {
	ctx := t.Context()
	s := agyStore(t, "one")
	if _, err := begin(ctx, s, clean); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEngineHost(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.writer.Exec(`INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('r','r',0,0,0);
 INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('s','r','root','p','open','',0);
 INSERT INTO boxes(id,session,host,image,size,state,reason,slice,created_at,updated_at,want) VALUES('b','s','one','old-image','agent','stopped','','existing',0,0,'run')`); err != nil {
		t.Fatal(err)
	}
	old, err := s.Box(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	next := old
	next.State = contract.BoxStarting
	e := contract.Event{ID: "wake", Room: "r", Time: time.Unix(1, 0), From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.BoxChanged{}}
	if ok, err := s.SetBoxLifecycle(ctx, old, next, time.Time{}, 0, e); err != nil || ok {
		t.Fatalf("warm wake committed: %t %v", ok, err)
	}
	if _, err := s.TransitionBox(ctx, old, next.State, "", e); err != sql.ErrNoRows {
		t.Fatalf("bypassed scheduler: %v", err)
	}
}

package store

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

func roleStore(t *testing.T) *Store {
	t.Helper()
	s := agyStore(t, "full")
	if err := s.AddHost(t.Context(), box.Host{Name: "shell", SSH: "private@route", NoAgents: true, ExecOnly: true, State: box.HostReady, EngineHost: new(bool)}); err != nil {
		t.Fatal(err)
	}
	return s
}

func roleEvidence(ctx context.Context, snapshot HostRegistrationSnapshot) ([]AgyHostEvidence, error) {
	out, _ := clean(ctx, snapshot)
	for i, r := range snapshot.Open() {
		if r.ExecOnly {
			out[i].Verified = false
			out[i].BindExecOnly(strings.Repeat("e", 32))
		}
	}
	return out, nil
}

func TestExecOnlyCutoverRequiresMatchingEvidence(t *testing.T) {
	ctx := t.Context()
	s := roleStore(t)
	for name, change := range map[string]func([]AgyHostEvidence){
		"physical success for shell": func(e []AgyHostEvidence) { e[1].execIdentity = [32]byte{}; e[1].Verified = true },
		"role on full host":          func(e []AgyHostEvidence) { e[0].Verified = false; e[0].BindExecOnly(strings.Repeat("a", 32)) },
		"failed full host":           func(e []AgyHostEvidence) { e[0].Verified = false; e[0].Detail = agyExecOnly },
		"unobserved shell":           func(e []AgyHostEvidence) { e[1].execIdentity = [32]byte{}; e[1].Detail = agyExecOnly },
		"mixed verdict":              func(e []AgyHostEvidence) { e[1].Verified = true },
		"failed stage":               func(e []AgyHostEvidence) { e[1].Stage = "registration" },
		"workspace":                  func(e []AgyHostEvidence) { e[1].Retained = []box.RetainedNamespace{{Box: "old"}} },
	} {
		t.Run(name, func(t *testing.T) {
			plan, err := s.PlanAgyCutover(ctx, roleEvidence)
			if err != nil {
				t.Fatal(err)
			}
			change(plan.Evidence)
			if _, err := s.BeginAgyCutover(ctx, plan, time.Now()); !errors.Is(err, ErrAgyCutoverImpossible) {
				t.Fatal("accepted stale evidence", err)
			}
		})
	}
	if err := s.AddHost(ctx, box.Host{Name: "other", SSH: "private@other", NoAgents: true, ExecOnly: true, State: box.HostReady, EngineHost: new(bool)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PlanAgyCutover(ctx, roleEvidence); !errors.Is(err, ErrAgyCutoverImpossible) {
		t.Fatal("accepted duplicate identities", err)
	}
	removeHost(t, s, "other")
	removeHost(t, s, "full")
	if _, err := s.PlanAgyCutover(ctx, roleEvidence); !errors.Is(err, ErrAgyCutoverImpossible) {
		t.Fatal("no compute was verified", err)
	}
}

func TestExecOnlyCutoverRechecksOwnership(t *testing.T) {
	for name, query := range map[string]string{
		"agents":               `UPDATE hosts SET agents=1 WHERE name='shell'`,
		"ci":                   `UPDATE hosts SET ci=1 WHERE name='shell'`,
		"sign-in":              `UPDATE hosts SET agy=1 WHERE name='shell'`,
		"pool box":             `UPDATE hosts SET box='b' WHERE name='shell'`,
		"engine":               `UPDATE hosts SET engine_host=1 WHERE name='shell'`,
		"unknown":              `UPDATE hosts SET engine_host=NULL WHERE name='shell'`,
		"route alias":          `UPDATE hosts SET ssh='private@route' WHERE name='full'`,
		"missing registration": `DELETE FROM host_registrations WHERE host='shell'`,
		"box":                  `UPDATE boxes SET host='shell'`,
		"retry":                `UPDATE boxes SET create_retry_host='shell'`,
		"retained":             `INSERT INTO retained_boxes(host,registration,box,room,session,slice,replacement,retired_at) VALUES('shell',2,'old','r','s','','new',0)`,
		"run":                  `INSERT INTO subscription_runs VALUES('run','sub','r','shell','agent',1)`,
		"service":              `INSERT INTO services(id,room,name,spec,generation,host,cpu_milli,mem_bytes,disk_bytes,want,state,updated_at,by_kind,by_id) VALUES('svc','r','app','{}',1,'shell',0,0,0,'run','held',1,'owner','')`,
		"service debt":         `INSERT INTO service_leftovers VALUES('shell','r','svc')`,
		"box debt":             `INSERT INTO room_leftovers VALUES('shell','r','old','')`,
		"slice debt":           `INSERT INTO room_leftovers VALUES('shell','r','','slice')`,
		"ambiguous debt":       `INSERT INTO room_leftovers VALUES('shell','','','')`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s := roleStore(t)
			if _, err := s.writer.Exec(`INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('r','r',0,0,0);
   INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('s','r','root','p','open','',0);
   INSERT INTO boxes(id,session,host,image,size,state,reason,slice,created_at,updated_at) VALUES('b','s','full','image','agent','deleted','','',0,0)`); err != nil {
				t.Fatal(err)
			}
			plan, err := s.PlanAgyCutover(ctx, roleEvidence)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.writer.Exec(query); err != nil {
				t.Fatal(err)
			}
			if current, err := s.AgyInspectionCurrent(ctx, plan.Snapshot); err != nil || current {
				t.Fatal("stale diagnostic", current, err)
			}
			if _, err := s.BeginAgyCutover(ctx, plan, time.Now()); !errors.Is(err, ErrAgyCutoverImpossible) {
				t.Fatal("began with contradictory role", err)
			}
			if _, err := s.PlanAgyCutover(ctx, roleEvidence); !errors.Is(err, ErrAgyCutoverImpossible) {
				t.Fatal("planned with contradictory role", err)
			}
		})
	}
}

func TestExecOnlyCutoverBindingSurvivesFailedRetries(t *testing.T) {
	ctx := t.Context()
	s := roleStore(t)
	if _, err := s.writer.Exec(`INSERT INTO room_leftovers VALUES('shell','removed-room','','')`); err != nil {
		t.Fatal(err)
	}
	plan, err := s.PlanAgyCutover(ctx, roleEvidence)
	if err != nil {
		t.Fatal(err)
	}
	hold, err := s.BeginAgyCutover(ctx, plan, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		var detail string
		var binding []byte
		var verified bool
		var debts int
		if err := s.Read().QueryRow(`SELECT detail,exec_identity,verified,(SELECT count(*) FROM room_leftovers WHERE host='shell') FROM agy_cutover_hosts WHERE registration=2`).Scan(&detail, &binding, &verified, &debts); err != nil || detail != agyExecOnly || verified || !bytes.Equal(binding, plan.Evidence[1].execIdentity[:]) || debts != 1 {
			t.Fatal("lost immutable role or frozen folder debt", err)
		}
		if roles, err := s.AgyExecOnlyHosts(ctx); err != nil || !slices.Equal(roles, []contract.AgyExecOnlyHost{{Host: "shell", Registration: 2, Recorded: true}}) {
			t.Fatal(roles, err)
		}
	}
	check()
	dir := filepath.Dir(s.lock.Name())
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	check()
	for _, failure := range []string{"identity", "physical", "unavailable", "ownership", "full failed", ""} {
		evidence, _ := roleEvidence(ctx, plan.Snapshot)
		switch failure {
		case "identity":
			evidence[1].BindExecOnly(strings.Repeat("a", 32))
		case "physical":
			evidence, _ = clean(ctx, plan.Snapshot)
		case "unavailable":
			evidence[1].execIdentity = [32]byte{}
		case "ownership":
			if _, err := s.writer.Exec(`INSERT INTO room_leftovers VALUES('shell','r','old','')`); err != nil {
				t.Fatal(err)
			}
		case "full failed":
			evidence[0].Verified = false
		}
		problems, err := s.RecordAgyEvidence(ctx, hold.ID, plan.Snapshot.Revision, evidence, time.Now())
		if err != nil || (len(problems) == 0) != (failure == "") {
			t.Fatal(failure, problems, err)
		}
		if failure == "ownership" {
			if _, err := s.writer.Exec(`DELETE FROM room_leftovers WHERE box='old'`); err != nil {
				t.Fatal(err)
			}
		}
		check()
	}
	if cut, _, err := s.AgyCutover(ctx); err != nil || !cut.Verified {
		t.Fatal(cut, err)
	}
}

func TestExecOnlyCutoverCannotBackfillAnOlderHold(t *testing.T) {
	ctx := t.Context()
	s := roleStore(t)
	if _, err := s.writer.Exec(`INSERT INTO agy_cutover(one,id,state,started_at,verified_at) VALUES(1,'older','held',1,0)`); err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.HostRegistrations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, inspect := range []func(context.Context, HostRegistrationSnapshot) ([]AgyHostEvidence, error){roleEvidence, clean, roleEvidence} {
		evidence, _ := inspect(ctx, snapshot)
		if problems, err := s.RecordAgyEvidence(ctx, "older", snapshot.Revision, evidence, time.Now()); err != nil || len(problems) == 0 {
			t.Fatal("accepted an older hold", problems, err)
		}
	}
	var recorded bool
	if err := s.Read().QueryRow(`SELECT EXISTS(SELECT 1 FROM agy_cutover_hosts WHERE registration=2 AND (verified OR exec_identity IS NOT NULL))`).Scan(&recorded); err != nil || recorded {
		t.Fatal("backfilled missing evidence", err)
	}
}

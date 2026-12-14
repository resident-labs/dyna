package store

import (
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
)

const dropHostRoleLedger = `ALTER TABLE deliveries DROP COLUMN runtime_retry;
 ALTER TABLE model_retry_inputs DROP COLUMN activation;
 DROP TRIGGER host_registration_exec;
 DROP INDEX host_registrations_exec_route;
 ALTER TABLE host_registrations DROP COLUMN exec_only_seen;
 ALTER TABLE agy_cutover_hosts DROP COLUMN exec_identity;
 ALTER TABLE agy_cutover DROP COLUMN begin_ledger;`

func TestHostRoleUpgradeOnlyMarksKnownRoutes(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.writer.Exec(dropHostRoleLedger + `
 UPDATE meta SET value='153' WHERE key='schema_version';
 INSERT INTO hosts(name,ssh,state,cpus,mem_bytes,disk_bytes,checked_at,exec_only,agents) VALUES
 ('a','route1','ready',0,0,0,0,1,0), ('b','route2','ready',0,0,0,0,0,0), ('c','route3','ready',0,0,0,0,1,0);
 DELETE FROM hosts WHERE name='c';
 INSERT INTO agy_cutover(one,id,state,started_at,verified_at) VALUES(1,'cut','verified',1,2);
 INSERT INTO agy_cutover_hosts(cutover,registration,host,verified,detail,at) VALUES('cut',1,'a',0,'unverified',1);`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var seen string
	if err := s.Read().QueryRow(`SELECT group_concat(host) FROM host_registrations WHERE exec_only_seen=1`).Scan(&seen); err != nil || seen != "a" {
		t.Fatal(seen, err)
	}
	var unknown bool
	if err := s.Read().QueryRow(`SELECT begin_ledger IS NULL AND exec_identity IS NULL FROM agy_cutover JOIN agy_cutover_hosts ON id=cutover`).Scan(&unknown); err != nil || !unknown {
		t.Fatal(unknown, err)
	}
	if _, err := s.writer.Exec("UPDATE agy_cutover_hosts SET verified=1,exec_identity=zeroblob(32)"); err == nil {
		t.Fatal("physically verified a host-command binding")
	}
	if err := s.RemoveHost(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginHostSetup(ctx, "reused", "route1", false, false); err == nil {
		t.Fatal("lost known route on removal")
	}
	for _, route := range []string{"route2", "route3"} {
		release, err := s.BeginHostSetup(ctx, "a", route, false, false)
		if err != nil {
			t.Fatal("invented a role for an old route", err)
		}
		release()
	}
}

func TestHostRegistrationRetainsExecOnlyRoutes(t *testing.T) {
	ctx := t.Context()
	s := agyStore(t, "full")
	h := box.Host{Name: "a", SSH: "route1", State: box.HostReady, ExecOnly: true, NoAgents: true}
	if err := s.AddHost(ctx, h); err != nil {
		t.Fatal(err)
	}
	if _, err := s.writer.Exec("UPDATE hosts SET ssh='route2' WHERE name='a'"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveHost(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if started, err := s.StartPoolNode(ctx, Pool{Name: "p", Max: 1}, box.Host{Name: "node"}); err != nil || !started {
		t.Fatal(started, err)
	}
	for _, route := range []string{"route1", "route2"} {
		if _, err := s.BeginHostSetup(ctx, "other", route, false, false); err == nil {
			t.Fatal("compute setup on retired route")
		}
		if _, err := s.BeginHostSetup(ctx, "node", route, false, true); err == nil {
			t.Fatal("pool setup on retired route")
		}
		if err := s.AddHost(ctx, box.Host{Name: "other", SSH: route}); err == nil {
			t.Fatal("compute registration on retired route")
		}
		if err := s.FinishPoolNode(ctx, box.Host{Name: "node", Pool: "p", SSH: route}); err == nil {
			t.Fatal("pool registration on retired route")
		}
	}
	release, err := s.BeginHostSetup(ctx, h.Name, h.SSH, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := s.AddHost(ctx, h); err != nil {
		t.Fatal(err)
	}
	if a, _, err := s.AgyAdmission(ctx, h.Name, false); err != nil || a.Registration != 5 || !a.ExecOnly {
		t.Fatal(a, err)
	}
}

func TestAgyHoldKeepsOriginalRosterAcrossRetries(t *testing.T) {
	ctx := t.Context()
	s := agyStore(t, "one", "two")
	cut, err := begin(ctx, s, clean)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddHost(ctx, box.Host{Name: "three", SSH: "third"}); err == nil {
		t.Fatal("added a host during the hold")
	}
	for _, mutation := range []string{"", "UPDATE hosts SET ssh='moved' WHERE name='two'"} {
		if mutation != "" {
			if _, err := s.writer.Exec(mutation); err != nil {
				t.Fatal(err)
			}
		}
		snapshot, err := s.HostRegistrations(ctx)
		if err != nil {
			t.Fatal(err)
		}
		evidence, _ := clean(ctx, snapshot)
		if mutation == "" {
			evidence[0].Verified = false
		}
		problems, err := s.RecordAgyEvidence(ctx, cut.ID, snapshot.Revision, evidence, time.Now())
		if err != nil || len(problems) == 0 {
			t.Fatal("verified a changed roster", problems, err)
		}
		if mutation != "" && !strings.Contains(strings.Join(problems, ";"), "since the cutover began") {
			t.Fatal(problems)
		}
	}
}

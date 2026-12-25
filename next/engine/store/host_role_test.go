package store

import (
	"errors"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// Fixtures through schema 120 already dropped the whole agents table.
const dropHostRoleLedger = dropQuotaNotice + dropRuntimeRecovery + `
 ALTER TABLE model_retry_inputs DROP COLUMN activation;
 DROP TRIGGER host_registration_exec;
 DROP INDEX host_registrations_exec_route;
 ALTER TABLE host_registrations DROP COLUMN exec_only_seen;
 ALTER TABLE agy_cutover_hosts DROP COLUMN exec_identity;
 ALTER TABLE agy_cutover DROP COLUMN begin_ledger;`

const dropAfter153 = dropRoomWants + dropAgentResults + dropHostRoleLedger

func TestHostRoleUpgradeOnlyMarksKnownRoutes(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.writer.Exec(dropAfter153 + `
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
	if err := s.CheckHostSetup(ctx, "reused", "route1", false, false); err == nil {
		t.Fatal("lost known route on removal")
	}
	for _, route := range []string{"route2", "route3"} {
		if err := s.CheckHostSetup(ctx, "a", route, false, false); err != nil {
			t.Fatal("invented a role for an old route", err)
		}
	}
}

func hostTestStore(t *testing.T, hosts ...contract.HostName) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, name := range hosts {
		if err := s.AddHost(t.Context(), box.Host{Name: name, SSH: "user@" + string(name), State: box.HostReady, EngineHost: new(bool)}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestHostRegistrationRetainsExecOnlyRoutes(t *testing.T) {
	ctx := t.Context()
	s := hostTestStore(t, "full")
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
		if err := s.CheckHostSetup(ctx, "other", route, false, false); err == nil {
			t.Fatal("compute setup on retired route")
		}
		if err := s.CheckHostSetup(ctx, "node", route, false, true); err == nil {
			t.Fatal("pool setup on retired route")
		}
		if err := s.AddHost(ctx, box.Host{Name: "other", SSH: route}); err == nil {
			t.Fatal("compute registration on retired route")
		}
		if err := s.FinishPoolNode(ctx, box.Host{Name: "node", Pool: "p", SSH: route}); err == nil {
			t.Fatal("pool registration on retired route")
		}
	}
	if err := s.CheckHostSetup(ctx, h.Name, h.SSH, true, false); err != nil {
		t.Fatal(err)
	}
	if err := s.AddHost(ctx, h); err != nil {
		t.Fatal(err)
	}
	if a, err := s.HostAdmission(ctx, h.Name); err != nil || a.Registration != 5 || !a.ExecOnly {
		t.Fatal(a, err)
	}
}

// Historical inventory cannot hold a host, but a stale driver still cannot
// follow a name or SSH route to a new registration.
func TestHostAdmissionIndependentOfRetiredInventory(t *testing.T) {
	ctx := t.Context()
	s := hostTestStore(t, "one")
	if _, err := s.writer.Exec("INSERT INTO agy_cutover(one,id,state,started_at,verified_at) VALUES(1,'cutover','held',1,0)"); err != nil {
		t.Fatal(err)
	}
	first, err := s.HostAdmission(ctx, "one")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveHost(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	if started, err := s.StartPoolNode(ctx, Pool{Name: "p", Max: 1}, box.Host{Name: "node"}); err != nil || !started {
		t.Fatal(started, err)
	}
	if _, err := s.HostAdmission(ctx, "node"); !errors.Is(err, ErrNotFound) {
		t.Fatal("admitted incomplete registration", err)
	}
	if err := s.CheckHostSetup(ctx, "node", "ssh://node", false, true); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishPoolNode(ctx, box.Host{Name: "node", SSH: "ssh://node", Pool: "p", CheckedAt: time.UnixMilli(1)}); err != nil {
		t.Fatal(err)
	}
	if a, err := s.HostAdmission(ctx, "node"); err != nil || a.Destination != "ssh://node" {
		t.Fatal(a, err)
	}
	if err := s.AddHost(ctx, box.Host{Name: "one", SSH: first.Destination, State: box.HostReady}); err != nil {
		t.Fatal(err)
	}
	if next, err := s.HostAdmission(ctx, "one"); err != nil || next.Registration <= first.Registration || first.Equal(next) {
		t.Fatal(next, err)
	}
	if _, err := s.writer.Exec("UPDATE host_registrations SET ssh='wrong' WHERE host='node'"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HostAdmission(ctx, "node"); !errors.Is(err, ErrNotFound) {
		t.Fatal("admitted mismatched registration", err)
	}
}

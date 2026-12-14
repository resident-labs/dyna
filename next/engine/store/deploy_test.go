package store

import (
	"database/sql"
	"os"
	"testing"

	"github.com/resident-labs/dyna/box"
)

func TestDeployHostsBeforeLedger(t *testing.T) {
	dir := t.TempDir()
	path := (box.Layout{Data: dir}).Store()
	if hosts, err := DeployHosts(t.Context(), dir); err != nil || len(hosts) != 0 {
		t.Fatalf("first install: %+v %v", hosts, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("staging created a store: %v", err)
	}
	// A live v147 engine has full hosts but no immutable registrations yet.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT);
		INSERT INTO meta VALUES ('schema_version','147');
		CREATE TABLE hosts (name TEXT, ssh TEXT, state TEXT, exec_only INTEGER);
		INSERT INTO hosts VALUES ('ready','u@ready','ready',0)`); err != nil {
		t.Fatal(err)
	}
	if hosts, err := DeployHosts(t.Context(), dir); err != nil || len(hosts) != 0 {
		t.Fatalf("pre-ledger: %+v %v", hosts, err)
	}
	var tables int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='table'").Scan(&tables); err != nil || tables != 2 {
		t.Fatalf("schema changed: %d %v", tables, err)
	}
}

func TestDeployHostsReadsOldSchemaWithoutOpeningStore(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	ready := box.Host{Name: "ready", SSH: "user@ready", State: box.HostReady}
	for _, h := range []box.Host{ready, {Name: "offline", SSH: "user@offline", State: box.HostUnreachable}, {Name: "exec", SSH: "user@exec", State: box.HostReady, ExecOnly: true}} {
		if err := s.AddHost(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	// The new helper runs against the old engine's live schema before install.
	if _, err := s.writer.Exec(dropHostRoleLedger + "UPDATE meta SET value='153' WHERE key='schema_version'"); err != nil {
		t.Fatal(err)
	}
	hosts, err := DeployHosts(ctx, dir)
	if err != nil || len(hosts) != 1 || hosts[0].SSH != ready.SSH {
		t.Fatalf("snapshot: %+v %v", hosts, err)
	}
	if ok, err := hosts[0].Current(ctx, dir); err != nil || !ok {
		t.Fatalf("old registration: %v %v", ok, err)
	}
	var version int
	if err := s.Read().QueryRow("SELECT value FROM meta WHERE key='schema_version'").Scan(&version); err != nil || version != 153 {
		t.Fatalf("schema changed: %d %v", version, err)
	}
	// Only the new engine upgrades the ledger. Retries see the new role history.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if ok, err := hosts[0].Current(ctx, dir); err != nil || !ok {
		t.Fatalf("unchanged through upgrade: %v %v", ok, err)
	}
	if _, err := s.writer.Exec(`INSERT INTO host_registrations(host,ssh,origin,closed_at,exec_only_seen) VALUES ('retired','user@ready','live',1,1)`); err != nil {
		t.Fatal(err)
	}
	if ok, err := hosts[0].Current(ctx, dir); err != nil || ok {
		t.Fatalf("retry missed new route history: %v %v", ok, err)
	}
}

func TestDeployHostRequiresCurrentReadyComputeRoute(t *testing.T) {
	for _, change := range []string{
		"UPDATE hosts SET state='unreachable'",
		"UPDATE hosts SET exec_only=1",
		"UPDATE host_registrations SET ssh='elsewhere'",
		"UPDATE host_registrations SET closed_at=1",
		"INSERT INTO hosts(name,ssh,state,cpus,mem_bytes,disk_bytes,checked_at,exec_only) VALUES('alias','u@host','ready',0,0,0,0,1)",
	} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			s, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			ctx := t.Context()
			if err := s.AddHost(ctx, box.Host{Name: "host", SSH: "u@host", State: box.HostReady}); err != nil {
				t.Fatal(err)
			}
			hosts, err := DeployHosts(ctx, dir)
			if err != nil || len(hosts) != 1 {
				t.Fatalf("snapshot: %+v %v", hosts, err)
			}
			if _, err := s.writer.Exec(change); err != nil {
				t.Fatal(err)
			}
			if ok, err := hosts[0].Current(ctx, dir); err != nil || ok {
				t.Fatalf("stale retry: %v %v", ok, err)
			}
			if fresh, err := DeployHosts(ctx, dir); err != nil || len(fresh) != 0 {
				t.Fatalf("new snapshot: %+v %v", fresh, err)
			}
		})
	}
}

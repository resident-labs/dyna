package store

import (
	"database/sql"
	_ "embed"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestUpgradeRunsOneStep(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO meta(key,value) VALUES ('schema_version', ?)", strconv.Itoa(schemaVersion-1)); err != nil {
		t.Fatal(err)
	}
	stepsForTest := map[int][]string{schemaVersion - 1: {"CREATE TABLE probe (id INTEGER PRIMARY KEY)"}}
	if err := upgrade(db, schemaVersion-1, stepsForTest); err != nil {
		t.Fatal(err)
	}
	var value string
	if err := db.QueryRow("SELECT value FROM meta WHERE key = 'schema_version'").Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != strconv.Itoa(schemaVersion) {
		t.Fatalf("schema_version = %s, want %d", value, schemaVersion)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM probe").Scan(&count); err != nil {
		t.Fatal(err)
	}
}

// floorSchema is the schema a store holds at the floor, as sqlite3 .schema printed it on the live store, without FTS's
// own tables, which the virtual tables make. It moves with the floor.
//
//go:embed testdata/floor.sql
var floorSchema string

// floorStore writes a store at the floor into a new folder, with what setup adds to it.
func floorStore(t *testing.T, setup func(*sql.DB)) string {
	t.Helper()
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(floorSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO meta(key,value) VALUES ('format','dyna-v2'),('schema_version',?),('store_id','floor'),('created_commit','')", strconv.Itoa(floorVersion)); err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		setup(db)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestUpgradeFromTheFloor opens a store at the floor: every step from there runs, and the result is schema.sql.
func TestUpgradeFromTheFloor(t *testing.T) {
	s, err := Open(floorStore(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var value string
	if err := s.Read().QueryRow("SELECT value FROM meta WHERE key='schema_version'").Scan(&value); err != nil || value != strconv.Itoa(schemaVersion) {
		t.Fatalf("schema_version = %s, want %d: %v", value, schemaVersion, err)
	}
}

// TestStepsStartAtTheFloor holds the steps to the versions a store can still be at.
func TestStepsStartAtTheFloor(t *testing.T) {
	if floorVersion > schemaVersion {
		t.Fatalf("floor %d is above schema %d", floorVersion, schemaVersion)
	}
	if want := schemaVersion - floorVersion; len(steps) != want {
		t.Errorf("%d steps, want one for each of the %d versions from the floor", len(steps), want)
	}
	for version := floorVersion; version < schemaVersion; version++ {
		if _, ok := steps[version]; !ok {
			t.Errorf("no step from version %d", version)
		}
	}
}

// TestUpgradeStripsShellJobExitCode leaves every other byte of a job's body alone, and every other event's exitCode.
func TestUpgradeStripsShellJobExitCode(t *testing.T) {
	tail := `"exitCode\": caf\u00e9 \u003cb\u003e \\ \n\u0000 ☕"`
	type row struct{ kind, before, after string }
	rows := []row{
		{"shell.job.ended", `{"end":{"kind":"exit","code":3},"session":"ses_a","job":"job_1","exitCode":3,"tail":` + tail + `}`, `{"end":{"kind":"exit","code":3},"session":"ses_a","job":"job_1","tail":` + tail + `}`},
		{"shell.job.ended", `{"exitCode":-1,"end":{"kind":"stopped"},"session":"ses_a","job":"job_2","tail":""}`, `{"end":{"kind":"stopped"},"session":"ses_a","job":"job_2","tail":""}`},
		{"shell.job.ended", `{"end":{"kind":"exit"},"session":"ses_a","job":"job_3","tail":""}`, `{"end":{"kind":"exit"},"session":"ses_a","job":"job_3","tail":""}`},
		{"hook.finished", `{"subscription":"sub_a","result":"failed","exitCode":2}`, `{"subscription":"sub_a","result":"failed","exitCode":2}`},
		{"op.ran", `{"id":"op_a","state":"done","result":{"exitCode":0}}`, `{"id":"op_a","state":"done","result":{"exitCode":0}}`},
	}
	s, err := Open(floorStore(t, func(db *sql.DB) {
		for i, r := range rows {
			if _, err := db.Exec("INSERT INTO events(seq,id,at,type,from_kind,from_id,body) VALUES (?,?,1,?,'engine','',?)", i+1, strconv.Itoa(i), r.kind, []byte(r.before)); err != nil {
				t.Fatal(err)
			}
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i, r := range rows {
		var body []byte
		var storage string
		if err := s.Read().QueryRow("SELECT body,typeof(body) FROM events WHERE seq=?", i+1).Scan(&body, &storage); err != nil {
			t.Fatal(err)
		}
		if string(body) != r.after || storage != "blob" {
			t.Errorf("%d: got %s as %s, want %s", i, body, storage, r.after)
		}
		if _, err := contract.DecodeEventBody(contract.EventType(r.kind), body); err != nil {
			t.Errorf("%d: %v", i, err)
		}
	}
}

// TestUpgradeCarriesRootApprovesHostexec turns a current store back into a version 86 one, with one room that let its root
// approve host exec and one that did not. The upgrade keeps the first as the hostexec kind and drops the old column.
func TestUpgradeCarriesRootApprovesHostexec(t *testing.T) {
	dir := floorStore(t, nil)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"ALTER TABLE turns DROP COLUMN active_at",
		"ALTER TABLE rooms DROP COLUMN root_approves",
		"ALTER TABLE rooms ADD COLUMN root_approves_hostexec INTEGER NOT NULL DEFAULT 0",
		"INSERT INTO rooms(id,name,created_at,cpus,mem_bytes,root_approves_hostexec) VALUES ('room_on','on',1,0,0,1),('room_off','off',1,0,0,0)",
		"DROP TABLE session_branches",
		"DROP TABLE workflow_settings",
		"DROP INDEX deliveries_open; ALTER TABLE deliveries DROP COLUMN taken_at; ALTER TABLE turns DROP COLUMN model_sent_at; ALTER TABLE deliveries DROP COLUMN immediate",
		"DROP TABLE pr_stack_layers", "ALTER TABLE pr_owners DROP COLUMN stack",
		"ALTER TABLE pr_owners DROP COLUMN position",
		"ALTER TABLE hosts DROP COLUMN ci_scale",
		"ALTER TABLE hosts DROP COLUMN gpus",
		"ALTER TABLE boxes DROP COLUMN gpu_gib",
		"ALTER TABLE boxes DROP COLUMN gpu_index",
		"ALTER TABLE boxes DROP COLUMN create_retry_host",
		"ALTER TABLE rooms DROP COLUMN github_writes",
		"DROP TABLE service_feed_messages",
		"DROP TABLE service_outbox",
		"DROP TABLE service_leftovers",
		"DROP TABLE service_secrets",
		"DROP TABLE services",
		"DROP TABLE service_image_sizes",
		"DROP TABLE repo_heads",
		"DROP INDEX goals_holder; CREATE INDEX goals_holder ON goals(session) WHERE state='active'; ALTER TABLE goal_items DROP COLUMN parent; ALTER TABLE goals DROP COLUMN folded_goal; ALTER TABLE goals DROP COLUMN folded_item; ALTER TABLE workflow_runs DROP COLUMN released_steps; ALTER TABLE rooms DROP COLUMN advisor_profile; DROP TABLE agents; ALTER TABLE rooms DROP COLUMN git_signing; ALTER TABLE workflow_runs DROP COLUMN paused_steps; ALTER TABLE workflow_runs DROP COLUMN paused; DROP INDEX workflow_runs_service; DROP TABLE workflow_streaks; ALTER TABLE workflow_runs DROP COLUMN served; ALTER TABLE workflow_runs DROP COLUMN sub; ALTER TABLE workflow_runs DROP COLUMN key; DROP TABLE workflow_queue; DROP TABLE workflow_state; DROP TABLE workflow_subscriptions; ALTER TABLE room_repos DROP COLUMN pr_events; ALTER TABLE room_repos DROP COLUMN pr_census_at; ALTER TABLE workflow_steps DROP COLUMN event; ALTER TABLE workflow_steps DROP COLUMN progress_offset; ALTER TABLE workflow_steps DROP COLUMN tool_calls; ALTER TABLE workflow_steps DROP COLUMN last_activity; ALTER TABLE room_repos DROP COLUMN ci_hosts; ALTER TABLE workflow_steps DROP COLUMN raw_text; DROP TABLE browsers; ALTER TABLE rooms DROP COLUMN wants; ALTER TABLE sessions DROP COLUMN old_name; DROP TABLE todos; ALTER TABLE sessions DROP COLUMN soul; DROP TABLE vote_answers; DROP TABLE votes; ALTER TABLE rooms DROP COLUMN browser; ALTER TABLE turns DROP COLUMN harness; ALTER TABLE boxes DROP COLUMN harness; ALTER TABLE boxes DROP COLUMN can_handoff; ALTER TABLE room_repos DROP COLUMN step_branch_expiry; ALTER TABLE discord_routes DROP COLUMN bots; ALTER TABLE boxes DROP COLUMN agy; ALTER TABLE hosts DROP COLUMN agy; ALTER TABLE boxes DROP COLUMN launch_gen; ALTER TABLE sessions DROP COLUMN handoff; ALTER TABLE sessions DROP COLUMN cleared_at; ALTER TABLE turns DROP COLUMN cleared_at; ALTER TABLE retained_boxes DROP COLUMN epoch; ALTER TABLE retained_boxes DROP COLUMN digest; ALTER TABLE retained_boxes DROP COLUMN cutover; " + dropHostRoleLedger + " UPDATE meta SET value='86' WHERE key='schema_version'",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for id, want := range map[string]string{"room_on": `["hostexec"]`, "room_off": `[]`} {
		var got string
		if err := s.Read().QueryRow("SELECT root_approves FROM rooms WHERE id=?", id).Scan(&got); err != nil || got != want {
			t.Errorf("%s: root_approves = %q, want %s: %v", id, got, want, err)
		}
	}
	if _, err := s.Read().Exec("SELECT root_approves_hostexec FROM rooms"); err == nil {
		t.Error("root_approves_hostexec is still there")
	}
}

// A box held after failed archives, or mid-archive with a failure recorded, becomes a plain close at the upgrade: it is removed
// with nothing saved, and the archives table is gone.
func TestUpgradeTurnsHeldAndRetryingArchivesIntoPlainCloses(t *testing.T) {
	dir := floorStore(t, nil)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"CREATE TABLE archives (session TEXT NOT NULL, repo TEXT NOT NULL, ref TEXT NOT NULL, commit_sha TEXT NOT NULL, created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL, retry_at INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(session, repo))",
		"INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES ('r','r',0,0,0)",
		"INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES ('held','r','held','p','closing','',0),('retry','r','retry','p','closing','',0),('run','r','run','p','open','',0)",
		"INSERT INTO boxes(id,session,image,size,state,reason,slice,created_at,updated_at,want,failures,due_at) VALUES ('bh','held','','agent','stopped','archive failed','',0,0,'hold',5,0),('br','retry','','agent','closing','push failed','',0,0,'close',2,99999),('bn','run','','agent','ready','','',0,0,'run',0,0)",
		"DROP TABLE session_branches",
		"DROP TABLE workflow_settings",
		"DROP INDEX deliveries_open; ALTER TABLE deliveries DROP COLUMN taken_at; ALTER TABLE turns DROP COLUMN model_sent_at; ALTER TABLE deliveries DROP COLUMN immediate",
		"DROP TABLE pr_stack_layers", "ALTER TABLE pr_owners DROP COLUMN stack",
		"ALTER TABLE pr_owners DROP COLUMN position",
		"ALTER TABLE hosts DROP COLUMN ci_scale",
		"ALTER TABLE hosts DROP COLUMN gpus",
		"ALTER TABLE boxes DROP COLUMN gpu_gib",
		"ALTER TABLE boxes DROP COLUMN gpu_index",
		"ALTER TABLE boxes DROP COLUMN create_retry_host",
		"ALTER TABLE rooms DROP COLUMN github_writes",
		"DROP TABLE service_feed_messages",
		"DROP TABLE service_outbox",
		"DROP TABLE service_leftovers",
		"DROP TABLE service_secrets",
		"DROP TABLE services",
		"DROP TABLE service_image_sizes",
		"DROP TABLE repo_heads",
		"DROP INDEX goals_holder; CREATE INDEX goals_holder ON goals(session) WHERE state='active'; ALTER TABLE goal_items DROP COLUMN parent; ALTER TABLE goals DROP COLUMN folded_goal; ALTER TABLE goals DROP COLUMN folded_item; ALTER TABLE workflow_runs DROP COLUMN released_steps; ALTER TABLE rooms DROP COLUMN advisor_profile; DROP TABLE agents; ALTER TABLE rooms DROP COLUMN git_signing; ALTER TABLE workflow_runs DROP COLUMN paused_steps; ALTER TABLE workflow_runs DROP COLUMN paused; DROP INDEX workflow_runs_service; DROP TABLE workflow_streaks; ALTER TABLE workflow_runs DROP COLUMN served; ALTER TABLE workflow_runs DROP COLUMN sub; ALTER TABLE workflow_runs DROP COLUMN key; DROP TABLE workflow_queue; DROP TABLE workflow_state; DROP TABLE workflow_subscriptions; ALTER TABLE room_repos DROP COLUMN pr_events; ALTER TABLE room_repos DROP COLUMN pr_census_at; ALTER TABLE workflow_steps DROP COLUMN event; ALTER TABLE workflow_steps DROP COLUMN progress_offset; ALTER TABLE workflow_steps DROP COLUMN tool_calls; ALTER TABLE workflow_steps DROP COLUMN last_activity; ALTER TABLE room_repos DROP COLUMN ci_hosts; ALTER TABLE workflow_steps DROP COLUMN raw_text; DROP TABLE browsers; ALTER TABLE rooms DROP COLUMN wants; ALTER TABLE sessions DROP COLUMN old_name; DROP TABLE todos; ALTER TABLE sessions DROP COLUMN soul; DROP TABLE vote_answers; DROP TABLE votes; ALTER TABLE rooms DROP COLUMN browser; ALTER TABLE turns DROP COLUMN harness; ALTER TABLE boxes DROP COLUMN harness; ALTER TABLE boxes DROP COLUMN can_handoff; ALTER TABLE room_repos DROP COLUMN step_branch_expiry; ALTER TABLE discord_routes DROP COLUMN bots; ALTER TABLE boxes DROP COLUMN agy; ALTER TABLE hosts DROP COLUMN agy; ALTER TABLE boxes DROP COLUMN launch_gen; ALTER TABLE sessions DROP COLUMN handoff; ALTER TABLE sessions DROP COLUMN cleared_at; ALTER TABLE turns DROP COLUMN cleared_at; ALTER TABLE retained_boxes DROP COLUMN epoch; ALTER TABLE retained_boxes DROP COLUMN digest; ALTER TABLE retained_boxes DROP COLUMN cutover; " + dropHostRoleLedger + " UPDATE meta SET value='88' WHERE key='schema_version'",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for id, want := range map[string]string{"bh": "close closing  0 0", "br": "close closing  0 0", "bn": "run ready  0 0"} {
		var want0, state, reason string
		var failures, due int
		if err := s.Read().QueryRow("SELECT want,state,reason,failures,due_at FROM boxes WHERE id=?", id).Scan(&want0, &state, &reason, &failures, &due); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%s %s %s %d %d", want0, state, reason, failures, due); got != want {
			t.Errorf("%s: %q, want %q", id, got, want)
		}
	}
	if _, err := s.Read().Exec("SELECT 1 FROM archives"); err == nil {
		t.Error("the archives table is still there")
	}
}

// TestUpgradeSeedsTheHeadListWithTheStoredHeadSettled keeps git.main_ci_finished from reporting any head from before the list: the head a
// repository had read is listed settled, whatever ci_settled said of it, and a repository that had read none has an empty list.
func TestUpgradeSeedsTheHeadListWithTheStoredHeadSettled(t *testing.T) {
	dir := floorStore(t, func(db *sql.DB) {
		if _, err := db.Exec("INSERT INTO repos(repo,default_room,main_head) VALUES ('o/busy','room_x','newest'),('o/unread','room_x','')"); err != nil {
			t.Fatal(err)
		}
	})
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, err := s.Read().Query("SELECT repo,sha,settled FROM repo_heads ORDER BY repo,seq")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var repo, sha string
		var settled bool
		if err := rows.Scan(&repo, &sha, &settled); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s %s %t", repo, sha, settled))
	}
	if want := []string{"o/busy newest true"}; !slices.Equal(got, want) {
		t.Fatalf("seeded %v, want %v", got, want)
	}
	if _, err := s.Read().Exec("SELECT ci_settled FROM repos"); err == nil {
		t.Error("repos.ci_settled is still there")
	}
}

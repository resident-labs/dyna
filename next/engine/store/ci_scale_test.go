package store

import (
	"context"
	"database/sql"
	"github.com/resident-labs/dyna/box"
	"testing"
)

func TestCIScaleStoreMigrationAndPersistence(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.AddHost(ctx, box.Host{Name: "h"}); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", (box.Layout{Data: dir}).Store())
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"DROP INDEX deliveries_open; ALTER TABLE deliveries DROP COLUMN taken_at; ALTER TABLE turns DROP COLUMN model_sent_at; ALTER TABLE deliveries DROP COLUMN immediate",
		"DROP TABLE pr_stack_layers", "ALTER TABLE pr_owners DROP COLUMN stack", "ALTER TABLE pr_owners DROP COLUMN position", "ALTER TABLE hosts DROP COLUMN ci_scale", "DROP INDEX goals_holder; CREATE INDEX goals_holder ON goals(session) WHERE state='active'; ALTER TABLE goal_items DROP COLUMN parent; ALTER TABLE goals DROP COLUMN folded_goal; ALTER TABLE goals DROP COLUMN folded_item; ALTER TABLE workflow_runs DROP COLUMN released_steps; ALTER TABLE rooms DROP COLUMN advisor_profile; DROP TABLE agents; ALTER TABLE rooms DROP COLUMN git_signing; ALTER TABLE workflow_runs DROP COLUMN paused_steps; ALTER TABLE workflow_runs DROP COLUMN paused; DROP INDEX workflow_runs_service; DROP TABLE workflow_streaks; ALTER TABLE workflow_runs DROP COLUMN served; ALTER TABLE workflow_runs DROP COLUMN sub; ALTER TABLE workflow_runs DROP COLUMN key; DROP TABLE workflow_queue; DROP TABLE workflow_state; DROP TABLE workflow_subscriptions; ALTER TABLE room_repos DROP COLUMN pr_events; ALTER TABLE room_repos DROP COLUMN pr_census_at; ALTER TABLE workflow_steps DROP COLUMN event; ALTER TABLE workflow_steps DROP COLUMN progress_offset; ALTER TABLE workflow_steps DROP COLUMN tool_calls; ALTER TABLE workflow_steps DROP COLUMN last_activity; ALTER TABLE room_repos DROP COLUMN ci_hosts; ALTER TABLE workflow_steps DROP COLUMN raw_text; DROP TABLE browsers; ALTER TABLE rooms DROP COLUMN wants; ALTER TABLE sessions DROP COLUMN old_name; DROP TABLE todos; ALTER TABLE sessions DROP COLUMN soul; DROP TABLE vote_answers; DROP TABLE votes; ALTER TABLE rooms DROP COLUMN browser; DROP TABLE service_feed_messages; DROP TABLE service_outbox; ALTER TABLE services DROP COLUMN feed_in; ALTER TABLE services DROP COLUMN feed_out; ALTER TABLE services DROP COLUMN feed_last_at; ALTER TABLE turns DROP COLUMN harness; ALTER TABLE boxes DROP COLUMN harness; ALTER TABLE boxes DROP COLUMN can_handoff; ALTER TABLE room_repos DROP COLUMN step_branch_expiry; ALTER TABLE discord_routes DROP COLUMN bots; ALTER TABLE boxes DROP COLUMN agy; ALTER TABLE hosts DROP COLUMN agy; ALTER TABLE boxes DROP COLUMN launch_gen; ALTER TABLE sessions DROP COLUMN handoff; ALTER TABLE sessions DROP COLUMN cleared_at; ALTER TABLE turns DROP COLUMN cleared_at; ALTER TABLE retained_boxes DROP COLUMN epoch; ALTER TABLE retained_boxes DROP COLUMN digest; ALTER TABLE retained_boxes DROP COLUMN cutover; " + dropHostRoleLedger + " UPDATE meta SET value='97' WHERE key='schema_version'"} {
		if _, err = db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if h := hostSwitches(t, s, "h"); h.CIScale != 1 {
		t.Fatalf("migrated default: %+v", h)
	}
	n := 4
	if err = s.SetHostSwitches(ctx, "h", nil, nil, &n, false, hostSwitchEvent); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if h := hostSwitches(t, s, "h"); h.CIScale != 4 {
		t.Fatalf("reopened: %+v", h)
	}
	for _, bad := range []int{0, 5} {
		if err = s.SetHostSwitches(ctx, "h", nil, nil, &bad, false, hostSwitchEvent); err == nil {
			t.Fatalf("SQL constraint accepted %d", bad)
		}
	}
	if h := hostSwitches(t, s, "h"); h.CIScale != 4 {
		t.Fatalf("refused write changed capacity: %+v", h)
	}
}

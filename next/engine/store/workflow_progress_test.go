package store

import "testing"

func TestWorkflowProgressMigration(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.writer.Exec(`INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('room','room',0,0,0);
 INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('crew','room','crew','p','ready','',0);
 INSERT INTO workflow_runs(id,room,session,name,description,script,args,profiles,repo,commit_sha,image,state,started_at) VALUES('run','room','crew','test','','script','','[]','owner/repo','','','running',1);
 INSERT INTO workflow_steps(run,key,parent,kind,name,phase,profile,detail,state,input_tokens,started_at) VALUES('run','step','','agent','test','','p','','running',7,1);
 DROP INDEX workflow_runs_service; DROP TABLE workflow_streaks; ALTER TABLE workflow_runs DROP COLUMN served; DROP INDEX workflow_queue_key; ALTER TABLE workflow_queue DROP COLUMN boot; ALTER TABLE workflow_queue DROP COLUMN handovers; ALTER TABLE workflow_steps DROP COLUMN event; ALTER TABLE workflow_steps DROP COLUMN progress_offset;
 ALTER TABLE workflow_steps DROP COLUMN tool_calls;
 ALTER TABLE workflow_steps DROP COLUMN last_activity;
 ALTER TABLE room_repos DROP COLUMN ci_hosts; ALTER TABLE workflow_steps DROP COLUMN raw_text; DROP TABLE browsers; ALTER TABLE rooms DROP COLUMN browser; DROP TABLE service_feed_messages; DROP TABLE service_outbox; ALTER TABLE services DROP COLUMN feed_in; ALTER TABLE services DROP COLUMN feed_out; ALTER TABLE services DROP COLUMN feed_last_at; ALTER TABLE turns DROP COLUMN harness; ALTER TABLE boxes DROP COLUMN harness; ALTER TABLE boxes DROP COLUMN can_handoff; ALTER TABLE room_repos DROP COLUMN step_branch_expiry; ALTER TABLE discord_routes DROP COLUMN bots; DROP INDEX agents_run; ALTER TABLE agents DROP COLUMN run; ALTER TABLE agents DROP COLUMN node; ALTER TABLE boxes DROP COLUMN agy; ALTER TABLE hosts DROP COLUMN agy; ALTER TABLE boxes DROP COLUMN launch_gen; ALTER TABLE sessions DROP COLUMN handoff; ALTER TABLE sessions DROP COLUMN cleared_at; ALTER TABLE turns DROP COLUMN cleared_at; ALTER TABLE retained_boxes DROP COLUMN epoch; ALTER TABLE retained_boxes DROP COLUMN digest; ALTER TABLE retained_boxes DROP COLUMN cutover; ` + dropHostRoleLedger + ` UPDATE meta SET value='122' WHERE key='schema_version';`)
	if err != nil {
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
	var offset, calls, activity, input int64
	if err := s.Read().QueryRow("SELECT progress_offset,tool_calls,last_activity,input_tokens FROM workflow_steps").Scan(&offset, &calls, &activity, &input); err != nil || offset != 0 || calls != 0 || activity != 0 || input != 7 {
		t.Fatalf("migration %d %d %d %d: %v", offset, calls, activity, input, err)
	}
}

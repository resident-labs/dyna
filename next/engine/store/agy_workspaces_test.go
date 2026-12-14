package store

import "testing"

func TestAgyWorkspaceEligibility(t *testing.T) {
	const verified = `INSERT INTO agy_cutover(one,id,state,started_at,verified_at) VALUES(1,'cut','verified',1,2); `
	for _, tc := range []struct {
		name, change   string
		eligible, bind bool
	}{
		{"idle", "", true, true},
		{"other harness", `UPDATE boxes SET harness='pig'`, true, false},
		{"no handoff", `UPDATE sessions SET handoff=0`, true, false},
		{"current generation", `UPDATE boxes SET launch_gen=1`, true, false},
		{"wrong host", `UPDATE boxes SET host=NULL`, false, false},
		{"closed", `UPDATE sessions SET closed_at=1`, false, false},
		{"job", `UPDATE sessions SET shell_jobs=1`, false, false},
		{"worker", `INSERT INTO runtime_workers VALUES('s','','generation','agy','a',1)`, false, false},
		{"turn", `INSERT INTO turns(id,session,started_at,outcome,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens) VALUES('t','s',1,'','m',0,0,0,0)`, false, false},
		{"cleanup", `INSERT INTO room_leftovers VALUES('host','r','b','')`, false, false},
		{"waking", `UPDATE boxes SET want='run'`, false, false},
		{"held", `INSERT INTO agy_cutover(one,id,state,started_at,verified_at) VALUES(1,'cut','held',1,0); UPDATE boxes SET want='run'`, false, false},
		{"verified wake", verified + `UPDATE boxes SET want='run'`, true, true},
		{"verified start", verified + `UPDATE boxes SET state='starting',want='run'`, true, true},
		{"failed wake", verified + `UPDATE boxes SET state='failed',want='run'`, true, true},
		{"verified delete", verified + `UPDATE boxes SET want='discard'`, true, true},
		{"dormant", verified + `UPDATE boxes SET want='close'; UPDATE sessions SET state='closing'`, true, true},
		{"closing", verified + `UPDATE boxes SET state='closing',want='close'`, true, true},
		{"closed and detached", verified + `UPDATE boxes SET state='deleted',host=NULL; UPDATE sessions SET closed_at=2`, true, true},
		{"held retention", verified + `INSERT INTO retained_boxes(host,registration,box,room,session,slice,replacement,retired_at,digest) VALUES('host',(SELECT id FROM host_registrations WHERE host='host'),'b','r','s','','x',1,'digest')`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newHandoffRig(t).s
			if _, err := s.writer.Exec(`INSERT INTO hosts(name,ssh,state,cpus,mem_bytes,disk_bytes,checked_at) VALUES('host','user@host','ready',1,1,1,0);
 UPDATE boxes SET host='host',state='stopped',want='stop',harness='agy'; UPDATE sessions SET handoff=1; ` + tc.change); err != nil {
				t.Fatal(err)
			}
			rows, err := s.AgyWorkspaces(t.Context(), "host")
			if err != nil || (rows.Verified || rows.Owners["b"].Box == "b") != tc.eligible || rows.AllowBindOnly("b") != tc.bind {
				t.Fatalf("got %+v: %v", rows, err)
			}
		})
	}
}

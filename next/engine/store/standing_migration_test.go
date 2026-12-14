package store

import (
	"testing"
	"time"
)

func TestStandingUpgradeKeepsFiniteDeadlineAndMembers(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.writer.Exec(`ALTER TABLE deliveries DROP COLUMN runtime_retry; DROP TABLE standing_history; DROP TABLE standing_tasks;
 DROP TABLE task_sessions; DROP TABLE task_cycles;
 UPDATE meta SET value='158' WHERE key='schema_version';
 INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('r','r',1,1,1);
 INSERT INTO sessions(id,room,name,parent,profile,state,goal,created_at) VALUES
 ('root','r','root',NULL,'p','open','',1), ('a','r','lead','root','p','open','A',1), ('b','r','child','a','p','open','',1);
 INSERT INTO goals(room,number,session,text,done_when,state,created_at,updated_at) VALUES('r',1,'a','A','B','active',1,1)`); err != nil {
		t.Fatal(err)
	}
	for _, ddl := range steps[156] {
		if _, err := s.writer.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.writer.Exec(`INSERT INTO task_cycles VALUES('a','r','client',1,1,86400001,'running',0);
 INSERT INTO task_sessions VALUES('a','a'),('b','a');INSERT INTO loaded_skills VALUES('a','skill','old')`); err != nil {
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
	if err := compareSchema(s.writer); err != nil {
		t.Fatal(err)
	}
	task, err := s.TaskByClientID(t.Context(), "r", "client")
	if err != nil || task.Ongoing || task.Lead != "a" || task.Deadline.Sub(task.Started) != 24*time.Hour || task.Started.UnixMilli() != 1 {
		t.Fatalf("finite task: %+v %v", task, err)
	}
	var count int
	if err := s.Read().QueryRow(`SELECT count(*) FROM task_sessions m JOIN loaded_skills l ON l.session=m.lead WHERE m.lead='a'`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("members and skills: %d %v", count, err)
	}
}

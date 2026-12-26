package store

import (
	"context"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestOpenGoalItemsBecomeLists(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.writer.Exec(`INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('r','r',0,0,0);
INSERT INTO sessions(id,room,name,profile,state,goal,created_at,closed_at) VALUES('a','r','a','p','open','',0,NULL),('b','r','b','p','open','',0,NULL),('gone','r','gone','p','closed','',0,1);
INSERT INTO goals(room,number,session,text,done_when,state,created_at,updated_at) VALUES('r',1,'a','x','y','active',0,0),('r',2,'b','x','y','done',0,0),('r',3,'gone','x','y','active',0,0);
INSERT INTO goal_items(room,goal,number,parent,text,state,created_at,updated_at) VALUES('r',1,1,0,'A heading','open',0,1000),('r',1,2,1,'Run "all" tests','open',0,2000),('r',1,3,0,'Fixed','done',0,3000),('r',1,4,0,'Open the PR','open',0,4000),('r',2,1,0,'Old','open',0,0),('r',3,1,0,'Gone','open',0,0);
DROP TABLE todos; ALTER TABLE sessions DROP COLUMN old_name; ALTER TABLE sessions DROP COLUMN soul; DROP TABLE vote_answers; DROP TABLE votes;
UPDATE meta SET value='167' WHERE key='schema_version'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	steps, err := s.Todo(ctx, "a")
	if err != nil || len(steps) != 2 || steps[0].Text != `Run "all" tests` || steps[1].Text != "Open the PR" || steps[0].State != contract.TodoOpen || steps[0].Since.UnixMilli() != 2000 {
		t.Fatalf("list %+v: %v", steps, err)
	}
	var quiet bool
	if err := s.writer.QueryRow("SELECT nudged AND told FROM todos WHERE session='a'").Scan(&quiet); err != nil || !quiet {
		t.Fatalf("the update must not nudge idle sessions: %v, %v", quiet, err)
	}
	for _, id := range []contract.SessionID{"b", "gone"} {
		if steps, err := s.Todo(ctx, id); err != nil || len(steps) != 0 {
			t.Fatalf("%s: %+v, %v", id, steps, err)
		}
	}
}

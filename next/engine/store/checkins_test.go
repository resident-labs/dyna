package store

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/resident-labs/dyna/room"
)

func TestCheckinGoalItemCounts(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err := s.CreateRoom(ctx, "r", "room", time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	err = s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('holder','r','holder','p','open','',1);
			INSERT INTO boxes(id,session,image,size,state,reason,slice,created_at,updated_at) VALUES('box','holder','','agent','ready','','',0,0);
			INSERT INTO goals(room,number,session,text,done_when,state,created_at,updated_at) VALUES('r',40,'holder','standing work','new input','active',1,1);
		`)
		if err != nil {
			return err
		}
		for _, tc := range []struct {
			state string
			total int
			open  int
		}{
			{"", 0, 0},
			{"done", 1, 0},
			{"dropped", 2, 0},
			{"open", 3, 1},
		} {
			if tc.state != "" {
				if _, err := tx.ExecContext(ctx, `INSERT INTO goal_items(room,goal,number,text,state,created_at,updated_at) VALUES('r',40,?,'step',?,1,1)`, tc.total, tc.state); err != nil {
					return err
				}
			}
			sessions, _, err := s.readCheckinRoom(ctx, tx, "r")
			if err != nil {
				return err
			}
			if len(sessions) != 1 || sessions[0].Goal != "g40" || sessions[0].Total != tc.total || sessions[0].Open != tc.open {
				t.Fatalf("after %q: %+v, want total %d open %d", tc.state, sessions, tc.total, tc.open)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Session s holds a goal with an open item and has long been idle, with a child under it that holds no goal.
func TestCheckinReportsAnIdleHolderUnlessSomethingWillMoveIt(t *testing.T) {
	now := time.UnixMilli(1000 * time.Hour.Milliseconds())
	childTurn := func(quiet time.Duration) string {
		return fmt.Sprintf(`INSERT INTO turns(id,session,started_at,active_at,outcome,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens) VALUES('t','child',1,%d,'','',0,0,0,0);`, now.Add(-quiet).UnixMilli())
	}
	question := func(blocked int) string {
		return fmt.Sprintf(`INSERT INTO questions(id,room,session,text,state,asked_at,meanwhile,blocked) VALUES('q','r','s','which colour?','pending',1,'keep building',%d);`, blocked)
	}
	const ownerOperation = `INSERT INTO operations(id,kind,room,by_kind,by_id,class,state,card,args,args_sha256,created_at,expires_at) VALUES('op','hostexec','r','session','s','owner','pending','{}','{}','',1,0);`
	const failedTurn = `INSERT INTO turns(id,session,started_at,ended_at,outcome,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens) VALUES('f','s',1,2,'failed','',0,0,0,0); INSERT INTO checkins(session,failure) VALUES('s','turn');`
	for _, tc := range []struct {
		name     string
		change   string
		reported bool
	}{
		{"nothing to wait for", "", true},
		{"a question that blocks nothing", question(0), true},
		{"a blocked question", question(1), false},
		{"an owner approval", ownerOperation, false},
		{"an owner approval after a failed turn", ownerOperation + failedTurn, true},
		{"a shell job", "UPDATE sessions SET shell_jobs=1 WHERE id='s'", false},
		{"a host job", addHostJob, false},
		{"a working child", childTurn(room.CheckinHung - time.Minute), false},
		{"a hung child", childTurn(room.CheckinHung), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := responsibilityStore(t)
			if _, err := s.writer.Exec(`INSERT INTO sessions(id,room,name,parent,profile,state,goal,created_at) VALUES('child','r','child','s','p','open','',1);
				INSERT INTO boxes(id,session,image,size,state,reason,slice,created_at,updated_at) VALUES('rb','root','','agent','ready','','rb',0,0),('cb','child','','agent','ready','','cb',0,0);
				INSERT INTO goals(room,number,session,text,done_when,state,created_at,updated_at) VALUES('r',1,'s','ship it','shipped','active',1,1);
				INSERT INTO goal_items(room,goal,number,text,state,created_at,updated_at) VALUES('r',1,1,'step','open',1,1);` + tc.change); err != nil {
				t.Fatal(err)
			}
			if err := s.Write(t.Context(), func(tx *sql.Tx) error {
				sessions, _, err := s.readCheckinRoom(t.Context(), tx, "r")
				if err != nil {
					return err
				}
				plans := room.PlanCheckins(sessions, now)
				if !tc.reported && len(plans) != 0 || tc.reported && (len(plans) != 1 || plans[0].To != "root" || plans[0].Told["s"] != 1) {
					t.Errorf("reported %v, plans %+v", tc.reported, plans)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

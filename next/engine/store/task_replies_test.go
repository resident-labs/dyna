package store

import (
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

func TestEndedTaskJobDoesNotHoldParentReplies(t *testing.T) {
	for _, when := range []string{"before", "after"} {
		t.Run("cancel-"+when+"-settlement", func(t *testing.T) {
			ctx := t.Context()
			ch := contract.ReplyChannel{Kind: contract.ReplyFinal, Target: endTurnParent, Home: endTurnFeed}
			s, _ := endTurnFixture(t, []contract.ReplyChannel{ch}, contract.PostCreated{Text: "working", Home: endTurnFeed})
			if _, err := s.writer.Exec(`INSERT INTO goals(room,number,session,text,done_when,state,created_at,updated_at) VALUES('room',1,'child','work','done','active',1,1);
   INSERT INTO task_cycles(lead,room,client_id,goal,started_at,deadline,state) VALUES('child','room','key',1,1,?,'running');
   INSERT INTO task_sessions(session,lead) VALUES('child','child')`, time.Now().Add(time.Hour).UnixMilli()); err != nil {
				t.Fatal(err)
			}
			cancel := func() {
				if err := s.CancelTask(ctx, "room", endTurnParent, "child"); err != nil {
					t.Fatal(err)
				}
			}
			if when == "before" {
				cancel()
			}
			endChildTurn(t, s, contract.TurnOutputRequest{Outcome: contract.TurnCompleted, ShellJobs: 1, Jobs: []contract.ShellJobID{"job"}, Final: "waiting"})
			if when == "after" {
				if debt, err := s.RepliesOwed(ctx, "child"); err != nil || len(debt) != 1 {
					t.Fatalf("missing reply obligation before cancellation: %+v %v", debt, err)
				}
				cancel()
			}
			if debt, err := s.RepliesOwed(ctx, "child"); err != nil || len(debt) != 0 {
				t.Fatalf("terminal debt: %+v %v", debt, err)
			}
			var busy bool
			if err := s.Read().QueryRow("SELECT " + childAtWork + " FROM sessions c WHERE c.id='child'").Scan(&busy); err != nil || busy {
				t.Fatalf("job still holds parent: %v %v", busy, err)
			}
		})
	}
}

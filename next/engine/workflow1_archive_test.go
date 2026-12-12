package engine

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// Seed the rows that the switch release left. A finished step copied by a resume
// keeps its original transcript, even though both crews have since closed.
func TestArchivedWorkflowTranscriptAndEvent(t *testing.T) {
	s, room, crew, ctx := setup(t)
	s.SetLayout(box.Layout{Data: t.TempDir()})
	turn := nextTurn(t, s, ctx, crew)
	data := fmt.Sprintf(`{"type":"message","id":"user","message":{"role":"user","deliveryId":"%d"}}
{"type":"message","id":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"old result"}]}}
`, turn.Inputs[0].Delivery)
	if _, problem := appendTranscript(s, ctx, boxCaller(crew), "worker.jsonl", 0, data); problem != nil {
		t.Fatal(problem)
	}
	endTurn(t, s, ctx, crew, turn.Turn)
	if err := s.store.CloseSession(ctx, crew, contract.Event{ID: "close-crew", Room: room, Time: s.now(), From: ownerCaller, Body: contract.SessionClosed{Session: crew}}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO sessions(id,room,name,profile,state,goal,created_at,closed_at) VALUES('resumed',?1,'resumed','test','closed','',4,5);
  INSERT INTO workflow_runs(id,room,session,name,description,script,args,profiles,repo,commit_sha,image,state,started_at,resumes)
  VALUES('first',?1,?2,'audit','','','{}','[]','','','','done',1,''),('second',?1,'resumed','audit','','','{}','[]','','','','done',4,'first');
  INSERT INTO workflow_steps(run,key,parent,kind,name,phase,profile,detail,state,transcript,started_at,ended_at)
  SELECT id,'step','','agent','check','','test','old prompt','done','worker.jsonl',2,3 FROM workflow_runs`, room, crew)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.RecordEvent(ctx, contract.Event{ID: "old-end", Room: room, Time: s.now(), From: engineSender, Body: contract.WorkflowEnded{Run: "first", Session: crew, Name: "audit", State: contract.WorkflowDone, Steps: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.CheckWorkflowArchive(ctx); err != nil {
		t.Fatal(err)
	}
	if got := eventsOf[contract.WorkflowEnded](t, s, ctx, room); len(got) != 1 || got[0].Run != "first" || got[0].Steps != 1 {
		t.Fatalf("old event: %+v", got)
	}
	for _, session := range []contract.SessionID{crew, "resumed"} {
		got, problem := s.TranscriptRead(ctx, ownerCaller, contract.TranscriptReadRequest{Session: session, Step: "step"})
		if problem != nil || len(got.Turns) != 1 {
			t.Fatalf("%s: %+v %v", session, got, problem)
		}
		row := got.Turns[0]
		if row.DurationMS != 1 || len(row.Inputs) != 1 || row.Inputs[0].Text != "old prompt" || len(row.Items) != 1 || row.Items[0].Text != "old result" {
			t.Fatalf("%s: %+v", session, row)
		}
	}
}

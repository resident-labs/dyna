package engine

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestSwitchRequiredBeforeActiveWorkflowsBecomeArchives(t *testing.T) {
	s, room, crew, ctx := setup(t)
	turn := nextTurn(t, s, ctx, crew)
	exec := func(query string, args ...any) {
		t.Helper()
		if err := s.store.Write(ctx, func(tx *sql.Tx) error { _, err := tx.ExecContext(ctx, query, args...); return err }); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO workflow_runs(id,room,session,name,description,script,args,profiles,repo,commit_sha,image,state,started_at)
 VALUES('run',?,?,'audit','','','{}','[]','','','','running',1)`, room, crew)
	if err := s.store.CheckWorkflowArchive(ctx); err == nil || !strings.Contains(err.Error(), "switch build") {
		t.Fatalf("running v1 run: %v", err)
	}
	exec(`UPDATE workflow_runs SET state='stopped'`)
	// A crash between finishing the run and closing its crew can leave the session open.
	if err := s.store.CheckWorkflowArchive(ctx); err == nil || !strings.Contains(err.Error(), string(crew)) {
		t.Fatalf("ended run, open crew: %v", err)
	}
	if err := s.store.MarkClosing(ctx, crew, false, s.now()); err != nil {
		t.Fatal(err)
	}
	// The switch pass requests closure, but the box can still have an open turn.
	if session, err := s.store.Session(ctx, crew); err != nil || !session.Closing || session.Turn != turn.Turn {
		t.Fatalf("wanted a closing crew with an open turn, got %+v, %v", session, err)
	}
	if err := s.store.CheckWorkflowArchive(ctx); err == nil || !strings.Contains(err.Error(), string(crew)) {
		t.Fatalf("closing crew: %v", err)
	}
	if err := s.store.CloseSession(ctx, crew, contract.Event{ID: "close-crew", Room: room, Time: s.now(), From: ownerCaller, Body: contract.SessionClosed{Session: crew}}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.CheckWorkflowArchive(ctx); err != nil {
		t.Fatalf("closed crew: %v", err)
	}
	exec(`INSERT INTO subscriptions(id,scope,room,every_ms,wake_kind,wake_id,run_image,run_size,created_at) VALUES('sub_v1','room',?,1000,'','','','',1);
 INSERT INTO workflow_subscriptions(sub,script,args,key,latest,parent,include_own) VALUES('sub_v1','saved script','{}','',0,'',0)`, room)
	if err := s.store.CheckWorkflowArchive(ctx); err == nil || !strings.Contains(err.Error(), "switch build") {
		t.Fatalf("enabled v1 subscription: %v", err)
	}
	exec(`UPDATE subscriptions SET enabled=0 WHERE id='sub_v1'`)
	if err := s.store.CheckWorkflowArchive(ctx); err != nil {
		t.Fatal(err)
	}
	if _, problem := s.SubscriptionSetEnabled(ctx, ownerCaller, contract.SubscriptionSetEnabledRequest{ID: "sub_v1", Enabled: true}); problem == nil || !strings.Contains(problem.Message, "went with v1") {
		t.Fatalf("enabling v1: %v", problem)
	}
	got := listed(t, s, ctx, room, "sub_v1")
	if !got.Disabled || got.Subscription.Workflow == nil || got.Subscription.Workflow.Script != "saved script" || got.Subscription.Run != nil {
		t.Fatalf("archive: %+v", got)
	}
}

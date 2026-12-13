package runtime

import (
	"context"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestSessionReplaceBoxRootKeepsSessionAndOldWork(t *testing.T) {
	f := newRestartFixture(t)
	ctx := context.Background()
	f.exec(t, `INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('root','r','root','p','open','',0);
 INSERT INTO boxes(id,session,host,image,size,state,reason,slice,created_at,updated_at) VALUES('rootbox','root','old','image','agent','ready','','',0,0);
 UPDATE sessions SET parent='root' WHERE id='s';`)
	workspace, stack, _, _ := f.priorHost(t)
	f.exec(t, `UPDATE hosts SET ssh='user@host' WHERE name='old'; UPDATE hosts SET ssh='user@prior' WHERE name='prior'`)
	for _, name := range []contract.HostName{"old", "prior"} {
		if _, err := f.runtime.hosts[name].HoldsBox(ctx, "b"); err != nil {
			t.Fatal(err)
		}
	}
	root := contract.Principal{Kind: contract.PrincipalSession, Session: "root"}
	req := contract.SessionReplaceBoxRequest{Session: "s", Box: "b", Host: "new"}
	result, problem := f.svc.SessionReplaceBox(ctx, root, req)
	if problem != nil || result.Box == "" || result.Box == req.Box {
		t.Fatalf("replace: %+v %+v", result, problem)
	}
	fresh, err := f.st.Box(ctx, result.Box)
	if err != nil || fresh.Session != req.Session || fresh.Host != req.Host || fresh.State != contract.BoxPending {
		t.Fatalf("fresh binding %+v: %v", fresh, err)
	}
	events, err := f.st.Events(ctx, "r", 0, 10, []contract.EventType{"box.changed"})
	if err != nil || len(events) != 1 || events[0].From != root || events[0].Body.(contract.BoxChanged).Box != result.Box {
		t.Fatalf("audit: %+v %v", events, err)
	}
	notices, err := f.st.EventsPage(ctx, "r", 0, 0, 10, []contract.EventType{"session.restarted"}, req.Session)
	if err != nil || len(notices) != 1 || notices[0].From.Kind != contract.PrincipalEngine {
		t.Fatalf("notice: %+v %v", notices, err)
	}
	n := notices[0].Body.(contract.SessionRestarted)
	if n.Session != req.Session || n.PreviousBox != req.Box || n.PreviousHost != "old" {
		t.Fatalf("notice: %+v", n)
	}
	if _, problem := f.svc.SessionReplaceBox(ctx, root, req); problem == nil || problem.Code != contract.ErrConflict {
		t.Fatalf("stale request: %+v", problem)
	}
	assertRestartFile(t, f.workspace, "old-work", true)
	assertRestartFile(t, f.stack, "old-work", true)
	assertRestartFile(t, workspace, "prior-work", true)
	assertRestartFile(t, stack, "prior-work", true)
}

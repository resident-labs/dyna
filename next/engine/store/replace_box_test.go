package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

const replacementHosts = `INSERT INTO hosts(name,ssh,state,cpus,mem_bytes,disk_bytes,checked_at) VALUES('old','','ready',8,8589934592,107374182400,0),('prior','','ready',8,8589934592,107374182400,0),('new','user@new','ready',8,8589934592,107374182400,0);
 UPDATE boxes SET host='old',image='old-image',slice='old-slice',harness='pig',failures=2,gpu_gib=2,gpu_index=3;
 INSERT INTO room_leftovers(host,room,box,slice) VALUES('prior','r','b','prior-slice'),('old','r','b','old-slice');
 INSERT INTO box_workspaces(box,generation,conversations) VALUES('b','old-workspace',0);`

func replaceFixture(t *testing.T, s *Store, plan BoxReplacement, fresh contract.BoxID) (bool, error) {
	t.Helper()
	event := contract.Event{ID: "place", Room: "r", Time: time.Unix(1001, 0), From: contract.Principal{Kind: contract.PrincipalOwner}, Body: contract.BoxChanged{}}
	notice := contract.Event{ID: "notice", Room: "r", Time: event.Time, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.SessionRestarted{Session: "s"}}
	stopped := contract.Event{ID: "stopped", Room: "r", Time: event.Time, From: contract.Principal{Kind: contract.PrincipalSession, Session: "s"}, Body: contract.TurnEnded{Session: "s", Turn: plan.Interrupted, Outcome: contract.TurnStopped, Cause: contract.CauseInterrupted}}
	return s.ReplaceBox(t.Context(), plan, fresh, event, notice, stopped)
}

func TestReplacementRetainsAllAllocationsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	if _, err := s.writer.Exec(`INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('r','r',0,0,0);
 INSERT INTO sessions(id,room,name,profile,state,goal,created_at,repo,model_retry_at,model_retries) VALUES('s','r','s','p','open','goal',0,'o/repo',123,2);
 INSERT INTO session_branches(repo,branch,session,created_at) VALUES('o/repo','work','s',0);
 INSERT INTO turns(id,session,started_at,ended_at,outcome,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens) VALUES('previous','s',1,2,'completed','m',0,0,0,0);
 INSERT INTO boxes(id,session,image,size,state,reason,slice,created_at,updated_at,want) VALUES('b','s','','agent','failed','','',0,0,'stop');` + replacementHosts + `UPDATE turns SET harness='agy'; UPDATE boxes SET harness='agy',agy=1`); err != nil {
		t.Fatal(err)
	}
	plan, ok, err := s.PlanBoxReplacement(ctx, restartSnapshot(t, s, "s"), "new")
	if !ok || err != nil || len(plan.Allocations) != 2 {
		t.Fatalf("plan %+v: %v", plan, err)
	}
	if ok, err := replaceFixture(t, s, plan, "fresh"); !ok || err != nil {
		t.Fatalf("commit %v %v", ok, err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s = reopened
	rows, err := s.LifecycleBoxes(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %+v %v", rows, err)
	}
	b := rows[0]
	if b.ID != "fresh" || b.Host != "new" || b.State != contract.BoxPending || b.Want != WantRun || b.Session != "s" || b.Image != "" || b.Slice != "" || b.GPU != 2 || b.GPUCard != 0 || b.Failures != 0 || b.RetryHost != "" {
		t.Fatalf("new box inherited allocation state: %+v", b)
	}
	if pin, err := s.SessionPinnedHost(ctx, "r", "s"); err != nil || pin != "new" {
		t.Fatalf("pin %q %v", pin, err)
	}
	if allowed, err := s.CanRemoveBoxVolumes(ctx, "b", "old"); err != nil || allowed {
		t.Fatalf("retired cleanup %v: %v", allowed, err)
	}
	if _, err := s.Box(ctx, "b"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old binding: %v", err)
	}
	if ok, err := replaceFixture(t, s, plan, "stale"); ok || err != nil {
		t.Fatalf("stale commit %v %v", ok, err)
	}
	for _, host := range []contract.HostName{"old", "prior"} {
		if err := s.DrainHost(ctx, host); err == nil || !strings.Contains(err.Error(), "retained storage for box b") {
			t.Fatalf("retained host %s was drainable", host)
		}
		if err := s.CheckBoxAccess(ctx, host, "b"); !errors.Is(err, box.ErrRetained) {
			t.Fatalf("retired namespace accessible: %v", err)
		}
		if err := s.AddBoxLeftover(ctx, host, "r", "b", ""); err != nil {
			t.Fatal(err)
		}
		if debts, err := s.Leftovers(ctx, host); err != nil || len(debts) > 0 {
			t.Fatalf("cleanup debt %+v %v", debts, err)
		}
	}
	for _, q := range []string{
		`SELECT count(*)=2 FROM retained_boxes WHERE box='b' AND replacement='fresh' AND slice=host||'-slice'`,
		`SELECT count(*)=0 FROM box_workspaces`,
		`SELECT count(*)=1 FROM turns WHERE session='s' AND id='previous'`,
		`SELECT count(*)=1 FROM sessions WHERE id='s' AND repo='o/repo' AND model_retry_at=123 AND model_retries=2`,
		`SELECT count(*)=1 FROM session_branches WHERE session='s' AND branch='work'`,
		`SELECT count(*)=1 FROM deliveries WHERE to_id='s' AND wake=0 AND state='pending'`,
	} {
		var ok bool
		if err := s.Read().QueryRow(q).Scan(&ok); err != nil || !ok {
			t.Errorf("%s: %v %v", q, ok, err)
		}
	}
}

func TestReplacementKeepsParkedConversationOnNewWorkspace(t *testing.T) {
	r := newHandoffRig(t)
	if _, err := r.s.writer.Exec(replacementHosts); err != nil {
		t.Fatal(err)
	}
	r.computeHello("old-workspace")
	activation := r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)
	binding := ConversationBinding{Model: contract.ModelChoice{ID: "model"}, Harness: contract.HarnessPig, Activation: activation}
	r.owner("start")
	first, _ := r.dispatch("first", binding, false)
	worker := private.Conversation{Session: "s", Room: "r", Workspace: first.Workspace, Generation: first.Generation, Activation: activation, Model: first.Model}
	if claim, err := r.s.ClaimWorker(r.ctx, worker, first.Turn); err != nil || !claim.Fresh {
		t.Fatalf("first claim: %+v %v", claim, err)
	}
	if _, err := r.s.writer.Exec("UPDATE boxes SET state='stopped'"); err != nil {
		t.Fatal(err)
	}
	old := restartSnapshot(t, r.s, "s")
	if _, _, err := r.s.PlanBoxReplacement(r.ctx, old, "new"); !errors.Is(err, ErrReplacementRuntime) {
		t.Fatalf("open turn: %v", err)
	}
	r.end(first.Turn, contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
	plan, ok, err := r.s.PlanBoxReplacement(r.ctx, old, "new")
	if err != nil || !ok {
		t.Fatalf("parked worker: %+v %v", plan, err)
	}
	if ok, err := replaceFixture(t, r.s, plan, "fresh"); err != nil || !ok {
		t.Fatalf("commit: %v %v", ok, err)
	}
	if _, err := r.s.writer.Exec("UPDATE boxes SET state='ready' WHERE id='fresh'"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.NoteBoxHello(r.ctx, "fresh", contract.BoxHelloRequest{ComputeOnly: true, Conversations: true, Workspace: "new-workspace"}, ""); err != nil {
		t.Fatal(err)
	}
	r.owner("continue")
	next, _ := r.dispatch("next", binding, false)
	if next.Generation != first.Generation || next.Workspace != "new-workspace" {
		t.Fatalf("next conversation: %+v", next)
	}
	if _, err := r.s.ClaimWorker(r.ctx, worker, next.Turn); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old workspace: %v", err)
	}
	worker.Workspace = next.Workspace
	if claim, err := r.s.ClaimWorker(r.ctx, worker, next.Turn); err != nil || claim.Fresh || claim.Pending != next.Turn {
		t.Fatalf("resume claim: %+v %v", claim, err)
	}
}

func TestReplacementCASRefusesChangesDuringHostStop(t *testing.T) {
	for name, change := range map[string]string{
		"close":               `UPDATE sessions SET state='closing'`,
		"pause":               `UPDATE rooms SET paused_at=1`,
		"stop":                `UPDATE boxes SET want='stop'`,
		"reconnect":           `UPDATE boxes SET state='ready'`,
		"room rule":           `UPDATE rooms SET only_hosts='["old"]'`,
		"host rule":           `INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('other','other',0,0,0); INSERT INTO host_rooms VALUES('new','other')`,
		"host disabled":       `UPDATE hosts SET agents=0 WHERE name='new'`,
		"source lost":         `UPDATE hosts SET state='unreachable' WHERE name='prior'`,
		"ephemeral":           `UPDATE hosts SET pool='paid' WHERE name='old'`,
		"create problem":      `UPDATE hosts SET create_problem='create_failed' WHERE name='new'`,
		"job":                 `UPDATE sessions SET shell_jobs=1`,
		"handoff":             `UPDATE sessions SET handoff=1`,
		"workspace changed":   `UPDATE boxes SET harness=''; UPDATE box_workspaces SET conversations=1`,
		"worker":              `INSERT INTO runtime_workers VALUES('s','','fresh','fake','a',1)`,
		"prior route":         `UPDATE hosts SET ssh='another' WHERE name='prior'`,
		"target route":        `UPDATE hosts SET ssh='new' WHERE name='new'`,
		"target retention":    `INSERT INTO retained_boxes(host,registration,box,room,session,slice,replacement,retired_at) SELECT host,id,'other','r','other','','another',1 FROM host_registrations WHERE host='new'`,
		"target registration": `UPDATE hosts SET ssh='one' WHERE name='new'; UPDATE hosts SET ssh='two' WHERE name='new'`,
		"new debt":            `INSERT INTO room_leftovers(host,room,box,slice) VALUES('new','r','b','')`,
		"profile":             `UPDATE sessions SET profile='another'`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newHandoffRig(t)
			if _, err := r.s.writer.Exec(replacementHosts + `UPDATE boxes SET state='lost'`); err != nil {
				t.Fatal(err)
			}
			plan, ok, err := r.s.PlanBoxReplacement(r.ctx, restartSnapshot(t, r.s, "s"), "new")
			if !ok || err != nil {
				t.Fatal(err)
			}
			if _, err := r.s.writer.Exec(change); err != nil {
				t.Fatal(err)
			}
			if ok, err := replaceFixture(t, r.s, plan, "fresh"); ok {
				t.Fatalf("committed after %s: %v", name, err)
			}
			var untouched bool
			if err := r.s.Read().QueryRow(`SELECT EXISTS(SELECT 1 FROM boxes WHERE id='b' AND session='s') AND NOT EXISTS(SELECT 1 FROM retained_boxes WHERE box='b') AND NOT EXISTS(SELECT 1 FROM events)`).Scan(&untouched); err != nil || !untouched {
				t.Fatalf("changed binding: %v %v", untouched, err)
			}
		})
	}
}

func TestReplacementSettlesOnlyExplicitlyStoppedLegacyAttemptWithoutReplay(t *testing.T) {
	r := newHandoffRig(t)
	exec := func(q string) {
		t.Helper()
		if _, err := r.s.writer.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec(replacementHosts)
	r.owner("initial effect")
	if got := r.start("first"); got != "first" {
		t.Fatal(got)
	}
	r.owner("uncertain effect")
	if got := r.start("steer"); got != "first" {
		t.Fatal(got)
	}
	exec(`UPDATE boxes SET state='failed'; INSERT INTO conversation_receipts(session,seq,generation) SELECT to_id,seq,'' FROM deliveries WHERE queue IS NOT NULL`)
	old := restartSnapshot(t, r.s, "s")
	plan := func() (BoxReplacement, error) { p, _, err := r.s.PlanBoxReplacement(r.ctx, old, "new"); return p, err }
	if _, err := plan(); !errors.Is(err, ErrReplacementStop) {
		t.Fatalf("open turn: %v", err)
	}
	if _, running, err := r.s.RequestTurnStop(r.ctx, "s", r.now); err != nil || !running {
		t.Fatalf("stop %v %v", running, err)
	}
	exec(`INSERT INTO runtime_workers VALUES('s','','first','fake','a',1)`)
	if _, err := plan(); !errors.Is(err, ErrReplacementRuntime) {
		t.Fatalf("private worker: %v", err)
	}
	exec(`DELETE FROM runtime_workers`)
	p, err := plan()
	if err != nil || p.Interrupted != "first" {
		t.Fatalf("plan: %+v %v", p, err)
	}
	r.owner("new work")
	if ok, err := replaceFixture(t, r.s, p, "b"); ok || err != nil {
		t.Fatalf("invalid ID: %v %v", ok, err)
	}
	if stopped, err := r.s.StopRequested(r.ctx, "s"); err != nil || stopped != "first" {
		t.Fatalf("partial turn settlement: %s %v", stopped, err)
	}
	if ok, err := replaceFixture(t, r.s, p, "fresh"); !ok || err != nil {
		t.Fatalf("commit %v %v", ok, err)
	}
	exec(`UPDATE boxes SET state='ready',harness='pig'`)
	r.now = r.now.Add(10 * time.Second)
	turn, inputs, _, err := r.s.Dispatch(context.Background(), "s", "next", contract.Event{ID: "start-next", Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.TurnStarted{}}, false)
	if err != nil || turn != "next" || len(inputs) != 3 || !inputs[0].Uncertain || !inputs[0].Consumed || inputs[1].Consumed || inputs[2].Consumed {
		t.Fatalf("replayed side effects or lost owner input: %s %+v %v", turn, inputs, err)
	}
}

func TestReplacementRechecksStoppedAgyLaunch(t *testing.T) {
	for name, change := range map[string]string{
		"new marker":       `UPDATE sessions SET handoff=8`,
		"cleared marker":   `UPDATE sessions SET handoff=0`,
		"new launch":       `UPDATE boxes SET launch_gen=3`,
		"already launched": `UPDATE boxes SET launch_gen=7`,
		"other harness":    `UPDATE boxes SET harness='pig'`,
		"compute":          `UPDATE box_workspaces SET conversations=1`,
		"summary":          `INSERT INTO session_handoffs(session,generation,request,target,expires) VALUES('s','gen','ask','{}',0)`,
		"worker":           `INSERT INTO runtime_workers VALUES('s','','gen','fake','a',1)`,
		"stopped turn":     `INSERT INTO turns(id,session,started_at,outcome,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens,stop_requested_at,harness) VALUES('t','s',1,'','m',0,0,0,0,2,'agy')`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newHandoffRig(t)
			if _, err := r.s.writer.Exec(replacementHosts + `UPDATE boxes SET state='stopped',harness='agy',launch_gen=2; UPDATE sessions SET handoff=7`); err != nil {
				t.Fatal(err)
			}
			plan, ok, err := r.s.PlanBoxReplacement(r.ctx, restartSnapshot(t, r.s, "s"), "new")
			if !ok || err != nil {
				t.Fatalf("plan: %v %v", ok, err)
			}
			if _, err := r.s.writer.Exec(change); err != nil {
				t.Fatal(err)
			}
			if ok, err := replaceFixture(t, r.s, plan, "fresh"); ok {
				t.Fatalf("replaced after %s: %v", name, err)
			}
			if _, err := r.s.Box(r.ctx, "b"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAgyInterruptedReplacementRefusesUncertainTurn(t *testing.T) {
	for name, change := range map[string]string{
		"no stop":         `UPDATE turns SET stop_requested_at=NULL`,
		"runtime":         `INSERT INTO runtime_workers VALUES('s','','first','fake','a',1)`,
		"binding":         `INSERT INTO turn_conversations VALUES('first','gen','ws')`,
		"admission":       `INSERT INTO runtime_admissions VALUES('first')`,
		"later turn":      `UPDATE turns SET started_seq=99`,
		"unknown start":   `UPDATE turns SET started_seq=NULL`,
		"unknown harness": `UPDATE turns SET harness=''`,
		"launch":          `UPDATE boxes SET launch_gen=8`,
		"not stopped":     `UPDATE boxes SET state='lost'`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newHandoffRig(t)
			if _, err := r.s.writer.Exec(replacementHosts); err != nil {
				t.Fatal(err)
			}
			r.owner("old")
			if got := r.start("first"); got != "first" {
				t.Fatal(got)
			}
			if _, err := r.s.writer.Exec(`UPDATE boxes SET state='stopped',harness='agy',launch_gen=2; UPDATE sessions SET handoff=7; UPDATE turns SET harness='agy',stop_requested_at=2`); err != nil {
				t.Fatal(err)
			}
			plan, ok, err := r.s.PlanBoxReplacement(r.ctx, restartSnapshot(t, r.s, "s"), "new")
			if err != nil || !ok || plan.Interrupted != "first" {
				t.Fatal(plan, err)
			}
			if _, err := r.s.writer.Exec(change); err != nil {
				t.Fatal(err)
			}
			if ok, err := replaceFixture(t, r.s, plan, "fresh"); ok {
				t.Fatal("unsafe replacement", err)
			}
			if session, err := r.s.Session(r.ctx, "s"); err != nil || session.Turn != "first" || session.Box != "b" {
				t.Fatal(session, err)
			}
		})
	}
}

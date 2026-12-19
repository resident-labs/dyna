package engine

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/approve"
	"github.com/resident-labs/dyna/engine/store"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeHostexec struct {
	entered    chan struct{}
	release    chan struct{}
	mu         sync.Mutex
	started    bool
	stopped    bool
	stopCalled chan struct{}
}

func (f *fakeHostexec) RunHostexec(_ context.Context, a contract.HostexecRunArgs, _ contract.OpID) ([]byte, int, bool, error) {
	if a.Collect {
		return nil, 0, false, nil
	}
	close(f.entered)
	<-f.release
	return []byte("ok"), 0, false, nil
}
func (f *fakeHostexec) StopHostexec(context.Context, contract.HostName, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.started {
		f.stopped = true
	}
	f.stopCalled <- struct{}{}
	return nil
}
func TestHostexecSessionCloseStopsAndEndsGrant(t *testing.T) {
	s, room, worker, ctx := setup(t)
	runner := &fakeHostexec{entered: make(chan struct{}), release: make(chan struct{}), stopCalled: make(chan struct{}, 2)}
	s.SetHostexecRunner(runner)
	who := contract.Principal{Kind: contract.PrincipalSession, Session: worker}
	g := contract.Grant{ID: "grant_close", Kind: contract.GrantHostExec, Room: room, To: who, By: contract.Principal{Kind: contract.PrincipalOwner}, Created: s.now(), Hosts: []contract.HostName{"host"}}
	if err := s.store.CreateGrant(ctx, g); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfigureOperations(ctx, map[contract.OpKind]approve.Entry{"hostexec.run": s.HostexecRunEntry()}, time.Hour); err != nil {
		t.Fatal(err)
	}
	done := make(chan *contract.Error, 1)
	go func() {
		_, e := s.HostexecRun(ctx, who, contract.HostexecRunRequest{Host: "host", Command: "true"})
		done <- e
	}()
	<-runner.entered
	if _, e := s.SessionClose(ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.SessionCloseRequest{Session: worker}); e != nil {
		t.Fatal(e)
	}
	<-runner.stopCalled
	grants, err := s.store.ListActiveGrants(ctx, room, who, s.now())
	if err != nil || len(grants) != 0 {
		t.Fatalf("closed grants: %+v %v", grants, err)
	}
	runner.mu.Lock()
	runner.started = true
	runner.mu.Unlock()
	if err := s.StopHostexecs(ctx); err != nil {
		t.Fatal(err)
	}
	<-runner.stopCalled
	runner.mu.Lock()
	stopped := runner.stopped
	runner.mu.Unlock()
	close(runner.release)
	if e := <-done; e != nil || !stopped {
		t.Fatalf("late run: stopped=%v, error=%v", stopped, e)
	}
}

// stoppableHostexec runs until release closes or its scope is stopped, which ends it as a stopped scope would, and passes
// on the scopes it is asked to stop. It ignores its context, as a run on the host goes on when its caller leaves.
type stoppableHostexec struct {
	entered chan struct{}
	release chan struct{}
	stopped chan struct{}
	stops   chan string
}

func newStoppableHostexec() stoppableHostexec {
	return stoppableHostexec{entered: make(chan struct{}), release: make(chan struct{}), stopped: make(chan struct{}), stops: make(chan string, 4)}
}
func (f stoppableHostexec) RunHostexec(_ context.Context, a contract.HostexecRunArgs, _ contract.OpID) ([]byte, int, bool, error) {
	if a.Collect {
		return nil, 0, false, nil
	}
	close(f.entered)
	select {
	case <-f.release:
		return []byte("finished\n"), 0, false, nil
	case <-f.stopped:
		return nil, 143, false, nil
	}
}
func (f stoppableHostexec) StopHostexec(_ context.Context, _ contract.HostName, scope string) error {
	f.stops <- scope
	close(f.stopped)
	return nil
}

func hostexecRun(t *testing.T, s *Service, ctx context.Context, runner stoppableHostexec) {
	t.Helper()
	s.SetHostexecRunner(runner)
	if err := s.ConfigureOperations(ctx, map[contract.OpKind]approve.Entry{"hostexec.run": s.HostexecRunEntry()}, time.Hour); err != nil {
		t.Fatal(err)
	}
}

func hostexecRow(t *testing.T, s *Service, op contract.OpID) (string, bool) {
	t.Helper()
	var stopped string
	var ended sql.NullInt64
	if err := s.store.Read().QueryRow("SELECT stopped,ended_at FROM hostexec_runs WHERE op=?", op).Scan(&stopped, &ended); err != nil {
		t.Fatal(err)
	}
	return stopped, ended.Valid
}

func opRanWakes(t *testing.T, s *Service, to contract.SessionID) int {
	t.Helper()
	var wakes int
	if err := s.store.Read().QueryRow("SELECT count(*) FROM deliveries d JOIN events e ON e.seq=d.seq WHERE e.type='op.ran' AND d.to_id=? AND d.wake=1", to).Scan(&wakes); err != nil {
		t.Fatal(err)
	}
	return wakes
}

// A stop names the run by the client ID its run sent. The run's scope is stopped on the host, the run is stored as
// stopped, and its waiting caller gets that result.
func TestHostexecStopEndsTheRun(t *testing.T) {
	s, _, root, ctx := setupRoot(t)
	runner := newStoppableHostexec()
	hostexecRun(t, s, ctx, runner)
	who := contract.Principal{Kind: contract.PrincipalSession, Session: root}
	answered := make(chan contract.HostexecRunResponse, 1)
	go func() {
		res, _ := s.HostexecRun(ctx, who, contract.HostexecRunRequest{Host: "host", Command: "find / -name x", Timeout: contract.DurationMS(time.Hour.Milliseconds()), ClientID: "run-1"})
		answered <- res
	}()
	<-runner.entered
	if _, problem := s.HostexecStop(ctx, who, contract.HostexecStopRequest{ClientID: "other"}); problem == nil || problem.Code != contract.ErrNotFound {
		t.Fatalf("an unknown run: %+v", problem)
	}
	if _, problem := s.HostexecStop(ctx, who, contract.HostexecStopRequest{ClientID: "run-1"}); problem != nil {
		t.Fatal(problem)
	}
	op := (<-answered).Operation
	if scope := <-runner.stops; scope != "dyna-hostexec-"+string(op.ID)+".scope" {
		t.Fatalf("stopped %s", scope)
	}
	if op.Result == nil || op.Result.Error != "stopped by its session" || op.Result.Cause != "" {
		t.Fatalf("result %+v", op.Result)
	}
	if stopped, ended := hostexecRow(t, s, op.ID); stopped != string(store.HostexecStopped) || !ended {
		t.Fatalf("run stopped=%q ended=%v", stopped, ended)
	}
	// The run has ended, so a second stop does nothing.
	if _, problem := s.HostexecStop(ctx, who, contract.HostexecStopRequest{ClientID: "run-1"}); problem != nil {
		t.Fatal(problem)
	}
	if len(runner.stops) != 0 {
		t.Fatal("an ended run was stopped again")
	}
}

// A caller that goes away, as when the box's connection to the engine drops, leaves the run going. It ends as it would
// have, and its result wakes the session through op.ran.
func TestHostexecCallerLeavingLeavesTheRun(t *testing.T) {
	s, _, root, ctx := setupRoot(t)
	runner := newStoppableHostexec()
	hostexecRun(t, s, ctx, runner)
	who := contract.Principal{Kind: contract.PrincipalSession, Session: root}
	call, leave := context.WithCancel(ctx)
	answered := make(chan contract.HostexecRunResponse, 1)
	go func() {
		res, _ := s.HostexecRun(call, who, contract.HostexecRunRequest{Host: "host", Command: "make", Timeout: contract.DurationMS(time.Hour.Milliseconds()), ClientID: "run-1"})
		answered <- res
	}()
	<-runner.entered
	leave()
	op := (<-answered).Operation.ID
	before := opRanWakes(t, s, root)
	close(runner.release)
	waitForOperation(t, s, ctx, op, contract.OpDone)
	if len(runner.stops) != 0 {
		t.Fatal("a caller that left stopped its run")
	}
	if stopped, ended := hostexecRow(t, s, op); stopped != "" || !ended {
		t.Fatalf("run stopped=%q ended=%v", stopped, ended)
	}
	record, err := s.store.Operation(ctx, op)
	if err != nil || record.Operation.Result == nil || record.Operation.Result.Output != "finished\n" {
		t.Fatalf("result %+v: %v", record.Operation.Result, err)
	}
	if wakes := opRanWakes(t, s, root); wakes != before+1 {
		t.Fatalf("op.ran wakes went from %d to %d", before, wakes)
	}
	// After the grant expires a fresh command must fail. Replaying the
	// original key can still read its result, even with no command body.
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE grants SET expires_at=? WHERE to_id=?`, s.now().Add(-time.Minute).UnixMilli(), root)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, problem := s.HostexecRun(ctx, who, contract.HostexecRunRequest{Host: "host", Command: "make", ClientID: "new"}); problem == nil || problem.Code != contract.ErrNoGrant {
		t.Fatalf("new run after expiration: %+v", problem)
	}
	answer, problem := s.HostexecRun(ctx, who, contract.HostexecRunRequest{ClientID: "run-1"})
	if problem != nil || answer.Operation.ID != op || !answer.Notified || answer.Operation.Result == nil || answer.Operation.Result.Output != "finished\n" {
		t.Fatalf("replay after expiration: %+v, %v", answer, problem)
	}
}

func TestHostexecNoGrant(t *testing.T) {
	s, _, worker, ctx := setup(t)
	_, e := s.HostexecRun(ctx, contract.Principal{Kind: contract.PrincipalSession, Session: worker}, contract.HostexecRunRequest{Host: "host", Command: "true"})
	if e == nil || e.Code != contract.ErrNoGrant {
		t.Fatalf("got %+v", e)
	}
}

type completedHostexec struct {
	output []byte
	err    error
}

func (f completedHostexec) RunHostexec(_ context.Context, a contract.HostexecRunArgs, _ contract.OpID) ([]byte, int, bool, error) {
	if a.Collect {
		return nil, 0, false, nil
	}
	return f.output, 0, false, f.err
}
func (completedHostexec) StopHostexec(context.Context, contract.HostName, string) error { return nil }

func TestHostexecRunsTheCommandWithBash(t *testing.T) {
	s, room, root, ctx := setupRoot(t)
	s.SetHostexecRunner(completedHostexec{output: []byte("up\n")})
	if err := s.ConfigureOperations(ctx, map[contract.OpKind]approve.Entry{"hostexec.run": s.HostexecRunEntry()}, time.Hour); err != nil {
		t.Fatal(err)
	}
	who := contract.Principal{Kind: contract.PrincipalSession, Session: root}
	res, problem := s.HostexecRun(ctx, who, contract.HostexecRunRequest{Host: "host", Command: "uptime | wc -l"})
	if problem != nil {
		t.Fatal(problem)
	}
	args := res.Operation.Args.(contract.HostexecRunArgs)
	if !slices.Equal(args.Argv, []string{"bash", "-c", "uptime | wc -l"}) || args.Room != room || res.Operation.Result.Output != "up\n" {
		t.Fatalf("operation %+v", res.Operation)
	}
	if _, problem := s.HostexecRun(ctx, who, contract.HostexecRunRequest{Host: "host", Command: "  "}); problem == nil || problem.Code != contract.ErrInvalid {
		t.Fatalf("an empty command: %+v", problem)
	}
}

func TestHostexecLostFinishesOperationAndNotifies(t *testing.T) {
	s, _, root, ctx := setupRoot(t)
	s.SetHostexecRunner(completedHostexec{err: errors.New("master dropped")})
	if err := s.ConfigureOperations(ctx, map[contract.OpKind]approve.Entry{"hostexec.run": s.HostexecRunEntry()}, time.Hour); err != nil {
		t.Fatal(err)
	}
	res, e := s.HostexecRun(ctx, contract.Principal{Kind: contract.PrincipalSession, Session: root}, contract.HostexecRunRequest{Host: "host", Command: "true"})
	if e != nil || res.Operation.Result == nil || !strings.Contains(res.Operation.Result.Error, "master dropped") {
		t.Fatalf("result %+v error %+v", res, e)
	}
	var count int
	if err := s.store.Read().QueryRow("SELECT count(*) FROM events WHERE type='op.ran'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("op.ran count %d: %v", count, err)
	}
	var stopped string
	var ended sql.NullInt64
	if err := s.store.Read().QueryRow("SELECT stopped,ended_at FROM hostexec_runs WHERE op=?", res.Operation.ID).Scan(&stopped, &ended); err != nil || stopped != "lost" || ended.Valid {
		t.Fatalf("stopped %s ended %+v: %v", stopped, ended, err)
	}
}
func TestHostexecOutputFileRoomAccess(t *testing.T) {
	s, room, root, ctx := setupRoot(t)
	s.SetLayout(box.Layout{Data: t.TempDir()})
	s.SetHostexecRunner(completedHostexec{output: bytes.Repeat([]byte("a"), (64<<10)+1)})
	if err := s.ConfigureOperations(ctx, map[contract.OpKind]approve.Entry{"hostexec.run": s.HostexecRunEntry()}, time.Hour); err != nil {
		t.Fatal(err)
	}
	res, e := s.HostexecRun(ctx, contract.Principal{Kind: contract.PrincipalSession, Session: root}, contract.HostexecRunRequest{Host: "host", Command: "true"})
	if e != nil || res.Operation.Result == nil || res.Operation.Result.OutputFile == "" {
		t.Fatalf("result %+v error %+v", res, e)
	}
	hash := res.Operation.Result.OutputFile
	for _, tc := range []struct {
		room contract.RoomID
		want int
	}{{room, http.StatusOK}, {"other", http.StatusNotFound}} {
		rec := httptest.NewRecorder()
		s.Files(contract.Principal{Kind: contract.PrincipalSession, Session: root}, tc.room).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/files/"+hash, nil))
		if rec.Code != tc.want {
			t.Fatalf("room %s status %d want %d", tc.room, rec.Code, tc.want)
		}
	}
}

func TestHostexecApprovalAndSessionCloseRecheck(t *testing.T) {
	s, room, worker, ctx := setup(t)
	principal := contract.Principal{Kind: contract.PrincipalSession, Session: worker}
	grant := contract.Grant{ID: "grant_test", Kind: contract.GrantHostExec, Room: room, To: principal, Hosts: []contract.HostName{"host"}, By: contract.Principal{Kind: contract.PrincipalOwner}, Created: s.now()}
	if err := s.store.Write(ctx, func(tx *sql.Tx) error { return s.store.InsertGrant(tx, grant) }); err != nil {
		t.Fatal(err)
	}
	s.SetHostexecRunner(completedHostexec{})
	if err := s.ConfigureOperations(ctx, map[contract.OpKind]approve.Entry{"hostexec.run": s.HostexecRunEntry()}, time.Hour); err != nil {
		t.Fatal(err)
	}
	result, e := s.HostexecRun(ctx, principal, contract.HostexecRunRequest{Host: "host", Command: "true"})
	if e != nil || result.Operation.Class != contract.ClassAuto || result.Operation.State != contract.OpDone {
		t.Fatalf("result %+v error %+v", result, e)
	}
	if _, e = s.SessionClose(ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.SessionCloseRequest{Session: worker}); e != nil {
		t.Fatal(e)
	}
	if err := s.HostexecRunEntry().Check(ctx, result.Operation.Args, principal); err == nil {
		t.Fatal("closed session grant passed recheck")
	}
}

// A command whose quoted form cannot fit one environment string is refused before any run starts, with its size and the limit.
func TestHostexecRefusesACommandTooLongToQuote(t *testing.T) {
	s, room, worker, ctx := setup(t)
	who := contract.Principal{Kind: contract.PrincipalSession, Session: worker}
	g := contract.Grant{ID: "grant_long", Kind: contract.GrantHostExec, Room: room, To: who, By: contract.Principal{Kind: contract.PrincipalOwner}, Created: s.now(), Hosts: []contract.HostName{"host"}}
	if err := s.store.CreateGrant(ctx, g); err != nil {
		t.Fatal(err)
	}
	_, e := s.HostexecRun(ctx, who, contract.HostexecRunRequest{Host: "host", Command: strings.Repeat("a\n", 70000)})
	if e == nil || e.Code != contract.ErrCommandTooLong || e.Message != "the command takes 210012 bytes once quoted for the host; one environment string holds at most 131061" {
		t.Fatalf("got %+v", e)
	}
}

func TestStandingTaskCannotReceiveHostGrantsOrRunHostJobs(t *testing.T) {
	s, room, rootID, ctx := setupRoot(t)
	root := contract.Principal{Kind: contract.PrincipalSession, Session: rootID}
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	made, problem := s.TaskStart(ctx, root, taskRequest())
	if problem != nil {
		t.Fatal(problem)
	}
	lead := contract.Principal{Kind: contract.PrincipalSession, Session: made.Task.Lead}
	// A finite task can receive a grant. Leave it in place to show that even
	// an existing grant cannot authorize a standing lead to launch a job.
	grant := contract.Grant{ID: "existing", Kind: contract.GrantHostExec, Room: room, To: lead, Hosts: []contract.HostName{"host"}, By: owner, Created: s.now()}
	if err := s.store.CreateGrant(ctx, grant); err != nil {
		t.Fatal(err)
	}
	sqlExec(t, s.store, `INSERT INTO standing_tasks(lead,cycle,state,every_ms,duration_ms,due_at,goal_text,done_when,brief) VALUES(?,1,'running',60000,3600000,0,'A','B','')`, lead.Session)
	s.SetHostexecRunner(completedHostexec{output: []byte("ok")})
	if err := s.ConfigureOperations(ctx, map[contract.OpKind]approve.Entry{"hostexec.grant": s.HostexecGrant(), "hostexec.run": s.HostexecRunEntry()}, time.Hour); err != nil {
		t.Fatal(err)
	}
	args := contract.HostexecGrantArgs{Room: room, To: lead, Hosts: []contract.HostName{contract.AllHosts}, Reason: "Inspect logs"}
	req := contract.OpSubmitRequest{Operation: contract.Operation{Room: room, Kind: args.OpKind(), Args: args}}
	for _, caller := range []contract.Principal{lead, root, owner} {
		if _, p := s.OpSubmit(ctx, caller, req); p == nil || p.Code != contract.ErrForbidden {
			t.Fatalf("grant from %+v: %v", caller, p)
		}
	}
	grant.ID = "another"
	if err := s.store.CreateGrant(ctx, grant); !errors.Is(err, store.ErrStandingHostexec) {
		t.Fatalf("direct grant: %v", err)
	}
	run := contract.HostexecRunRequest{Host: "host", Command: "true", ClientID: "job"}
	if _, p := s.HostexecRun(ctx, lead, run); p == nil || p.Code != contract.ErrForbidden {
		t.Fatalf("host job: %v", p)
	}
	if err := s.store.StartHostexec(ctx, store.HostexecRun{Op: "queued", Grant: "existing", Host: "host"}, lead, room, s.now()); !errors.Is(err, store.ErrStandingHostexec) {
		t.Fatalf("queued start: %v", err)
	}
	if n := rows(t, s.store, "SELECT count(*) FROM operations WHERE kind IN ('hostexec.grant','hostexec.run')"); n != 0 {
		t.Fatalf("recorded %d prohibited requests", n)
	}
	if got, p := s.HostexecRun(ctx, root, run); p != nil || got.Operation.State != contract.OpDone {
		t.Fatalf("ordinary session: %+v %v", got, p)
	}
}

func TestHostexecRunValidatesJobMetadata(t *testing.T) {
	s, _, root, ctx := setupRoot(t)
	who := contract.Principal{Kind: contract.PrincipalSession, Session: root}
	for _, bad := range []contract.HostexecRunRequest{
		{Job: "job_123456789ab"}, {Job: "job_123456789abc0"}, {Job: "job_123456789abC"}, {Job: "job_123456789abg"}, {Job: "not_123456789abc"}, {Description: strings.Repeat("é", 513)},
	} {
		bad.Host, bad.Command = "host", "true"
		if _, problem := s.HostexecRun(ctx, who, bad); problem == nil || problem.Code != contract.ErrInvalid {
			t.Fatalf("invalid job metadata accepted: %v", problem)
		}
	}
}

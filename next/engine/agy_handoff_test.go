package engine

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/harness/testutil"
)

func readySession(t *testing.T, s *Service, sid contract.SessionID) {
	t.Helper()
	err := s.store.Write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE boxes SET state='ready',can_handoff=1,harness=(CASE WHEN (SELECT profile FROM sessions WHERE id=boxes.session) IN ('gem','gem2') THEN 'agy' ELSE 'pig' END) WHERE session=?", sid)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func startOn(t *testing.T, s *Service, room contract.RoomID, name string, profile contract.ProfileName, host contract.HostName) contract.SessionID {
	t.Helper()
	res, e := s.SessionStart(t.Context(), contract.Principal{Kind: contract.PrincipalOwner}, contract.SessionStartRequest{Room: room, Name: name, Profile: profile, Host: host, Goal: "Do the work"})
	if e != nil {
		t.Fatal(e)
	}
	return res.Session
}

// Recreate the durable state an upgraded engine sees. The public start
// method no longer assigns agy, even on a signed-in host.
func legacySession(t *testing.T, s *Service, room contract.RoomID, name string) contract.SessionID {
	t.Helper()
	sid := startOn(t, s, room, name, "other", "hermeslab")
	sqlExec(t, s.store, "UPDATE sessions SET profile='gem' WHERE id=?", sid)
	sqlExec(t, s.store, "UPDATE boxes SET agy=1,harness='agy' WHERE session=?", sid)
	return sid
}

func TestLegacyAgyNeedsVerifiedRecreationForPiG(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	sid := legacySession(t, s, room, "mover")
	readySession(t, s, sid)
	caller := boxCaller(sid)
	refuse := func() {
		t.Helper()
		if _, p := s.BoxChannel(contract.WithComputeCoreReady(ctx, true), caller, "old"); p == nil || p.Code != contract.ErrConflict {
			t.Fatal("channel", p)
		}
		if d, err := s.dispatchConversation(contract.WithComputeCoreReady(ctx, true), sid, "bad", contract.Event{}, true, false, ""); err != nil || d.Turn != "" {
			t.Fatal("dispatch", d, err)
		}
	}
	wakeSession(t, s, ctx, room, sid)
	refuse()
	if _, p := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: sid, Profile: "other"}); p != nil {
		t.Fatal(p)
	}
	refuse()
	gen := launchGen(t, s, sid)
	host := &inspectHost{}
	s.boxes = host
	req := contract.BoxHelloRequest{CanHandoff: true, LaunchGen: gen}
	for _, status := range []box.ContainerStatus{{}, {Running: true}, {Running: true, StaleLayout: true, Handoff: strconv.FormatInt(gen, 10)}} {
		host.status, host.found = status, status.Running
		if _, p := s.BoxHello(ctx, caller, req); p == nil || p.Code != contract.ErrConflict {
			t.Fatal("unverified", status, p)
		}
		refuse()
	}
	host.status.StaleLayout = false
	hello, p := s.BoxHello(ctx, caller, req)
	if p != nil || !hello.Handoff || hello.Harness != contract.HarnessPig || hello.Agy != nil {
		t.Fatalf("recreated: %+v %v", hello, p)
	}
	if _, p := s.BoxChannel(contract.WithComputeCoreReady(ctx, true), caller, "new"); p != nil {
		t.Fatal(p)
	}
}

func TestHostJobDoesNotHoldTheBoxDuringRefresh(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	host := &dormantHost{}
	s.boxes = host
	resetLifecycle(s)
	sid := startOn(t, s, room, "host-job", "other", "hermeslab")
	passLifecycle(t, s, ctx)
	caller := boxCaller(sid)
	if _, problem := s.BoxHello(ctx, caller, contract.BoxHelloRequest{CanHandoff: true, LaunchGen: launchGen(t, s, sid)}); problem != nil {
		t.Fatal(problem)
	}
	if err := s.store.CreateGrant(ctx, contract.Grant{ID: "grant_switch", Kind: contract.GrantHostExec, Room: room, To: caller, By: owner, Created: s.now(), Hosts: []contract.HostName{"hermeslab"}}); err != nil {
		t.Fatal(err)
	}
	runner := newStoppableHostexec()
	release := sync.OnceFunc(func() { close(runner.release) })
	t.Cleanup(release)
	hostexecRun(t, s, ctx, runner)
	turns, disconnect := connectBox(t, s, ctx, sid, "")
	wakeSession(t, s, ctx, room, sid)
	var turn contract.TurnID
	select {
	case start := <-turns:
		turn = start.Turn
	case <-time.After(5 * time.Second):
		t.Fatal("no turn on the original box")
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	detached := make(chan struct{})
	go func() {
		defer close(detached)
		_, _ = s.HostexecRun(runCtx, caller, contract.HostexecRunRequest{Host: "hermeslab", Command: "true", ClientID: "host-job"})
	}()
	select {
	case <-runner.entered:
	case <-detached:
		t.Fatal("host run returned without starting")
	case <-time.After(5 * time.Second):
		t.Fatal("host run did not start")
	}
	jobs := []contract.ShellJobID{testJob}
	if _, problem := s.TurnOutput(ctx, caller, contract.TurnOutputRequest{Turn: turn, Outcome: contract.TurnCompleted, ShellJobs: 1, Jobs: jobs, HostJobs: jobs}); problem != nil {
		t.Fatal(problem)
	}
	session, err := s.store.Session(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	s.refreshBox(ctx, session)
	waitWant(t, s, ctx, sid, "stop")
	passLifecycle(t, s, ctx)
	if host.stops != 1 || stateOf(t, s, ctx, sid) != contract.BoxStopped {
		t.Fatalf("stops=%d state=%s", host.stops, stateOf(t, s, ctx, sid))
	}
	disconnect()
	cancelRun() // the original box's request ends, not the host run
	<-detached
	release()
	testutil.Eventually(t, 5*time.Second, "host result wake", func() bool { return opRanWakes(t, s, sid) == 1 })
	// The operation wake can start the next turn once the input batch window has passed.
	afterBatch := s.now().Add(store.InputBatchWindow)
	s.now = func() time.Time { return afterBatch }
	passLifecycle(t, s, ctx)
	if stateOf(t, s, ctx, sid) != contract.BoxStarting {
		t.Fatalf("host result did not start the replacement: state=%s", stateOf(t, s, ctx, sid))
	}
	hello, problem := s.BoxHello(ctx, caller, contract.BoxHelloRequest{CanHandoff: true, LaunchGen: launchGen(t, s, sid)})
	if problem != nil || hello.Harness != contract.HarnessPig {
		t.Fatalf("replacement hello: %+v, %v", hello, problem)
	}
	turns, _ = connectBox(t, s, ctx, sid, "")
	if text := turnInputs(t, turns); !strings.Contains(text, "finished\n") {
		t.Fatalf("replacement did not receive the host result: %q", text)
	}
	if len(runner.stops) != 0 || opRanWakes(t, s, sid) != 1 {
		t.Fatal("host run was stopped or its result did not wake the session exactly once")
	}
}

func TestHarnessSwitchToAgyRetired(t *testing.T) {
	s, room, _, owner := agySetup(t)
	sid := startOn(t, s, room, "away", "other", "host")
	_, e := s.SessionSetProfile(t.Context(), owner, contract.SessionSetProfileRequest{Session: sid, Profile: "gem"})
	if e == nil || e.Code != contract.ErrConflict || e.Message != contract.AgyLegacyRetired {
		t.Fatalf("err = %v", e)
	}
	if session, err := s.store.Session(t.Context(), sid); err != nil || session.Profile != "other" || session.Handoff {
		t.Fatalf("a refused switch changed the session: %+v %v", session, err)
	}
}

// An agy turn that was running when the owner moved the session to Pi ends under agy's rules: one wake at its reset, no Pi ladder,
// no account rotation, and the handoff stays for the restart on Pi.
func TestRunningAgyTurnEndsUnderAgyAfterASwitchToPig(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	sid := legacySession(t, s, room, "mid")
	readySession(t, s, sid)
	// The open turn predates retirement; an agy box cannot take one now.
	sqlExec(t, s.store, "UPDATE boxes SET harness='pig' WHERE session=?", sid)
	openTurn(t, s, ctx, room, sid, "t1")
	sqlExec(t, s.store, "UPDATE boxes SET harness='agy' WHERE session=?", sid)
	sqlExec(t, s.store, "UPDATE turns SET harness='agy' WHERE session=?", sid)
	if _, e := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: sid, Profile: "other"}); e != nil {
		t.Fatal(e)
	}
	if _, p := s.TurnOutput(ctx, boxCaller(sid), contract.TurnOutputRequest{Turn: "t1", Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed, ModelRetryAfterSeconds: 7}); p != nil {
		t.Fatal(p)
	}
	session, err := s.store.Session(ctx, sid)
	if err != nil || !session.Handoff {
		t.Fatalf("session: %+v %v", session, err)
	}
	var retries int
	var at int64
	if err := s.store.Read().QueryRowContext(ctx, "SELECT model_retries,model_retry_at FROM sessions WHERE id=?", sid).Scan(&retries, &at); err != nil || retries != 0 || at != s.now().Add(7*time.Second).UnixMilli() {
		t.Fatalf("retries %d at %d (want 0 at %d): %v", retries, at, s.now().Add(7*time.Second).UnixMilli(), err)
	}
}

func TestHarnessSwitchNeedsABoxThatCanHandOff(t *testing.T) {
	s, room, _, owner := agySetup(t)
	sid := legacySession(t, s, room, "old")
	_, e := s.SessionSetProfile(t.Context(), owner, contract.SessionSetProfileRequest{Session: sid, Profile: "other"})
	if e == nil || e.Code != contract.ErrConflict || !strings.Contains(e.Message, "cannot hand its conversation") {
		t.Fatalf("err = %v", e)
	}
}

func TestSwitchRefusesAClosingSession(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	sid := startOn(t, s, room, "closing", "other", "hermeslab")
	readySession(t, s, sid)
	if err := s.store.MarkClosing(ctx, sid, false, s.now()); err != nil {
		t.Fatal(err)
	}
	_, p := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: sid, Profile: "gem"})
	after, err := s.store.Session(ctx, sid)
	if p == nil || err != nil || after.Profile != "other" || after.Handoff {
		t.Fatalf("err=%v session=%+v read=%v", p, after, err)
	}
}

func TestHelloNamesEachHandoff(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	sid := legacySession(t, s, room, "gen")
	readySession(t, s, sid)
	if _, e := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: sid, Profile: "other"}); e != nil {
		t.Fatal(e)
	}
	hello := func() contract.BoxHelloResponse {
		s.boxes = &inspectHost{found: true, status: box.ContainerStatus{Running: true, Handoff: strconv.FormatInt(launchGen(t, s, sid), 10)}}
		res, p := s.BoxHello(ctx, boxCaller(sid), contract.BoxHelloRequest{CanHandoff: true, LaunchGen: launchGen(t, s, sid)})
		if p != nil {
			t.Fatal(p)
		}
		return res
	}
	first, again := hello(), hello()
	if !first.Handoff || first.HandoffGen == "" || first.HandoffGen != again.HandoffGen {
		t.Fatalf("a repeated hello changed the handoff: %q %q", first.HandoffGen, again.HandoffGen)
	}
}

// The fence is stored: a session whose box has not started since the switch is stale with no refresh mark, as after an engine
// restart, and is not once the box has said hello again.
func TestStoredFenceMakesTheBoxStale(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	sid := legacySession(t, s, room, "fenced")
	readySession(t, s, sid)
	if s.Stale(sid) {
		t.Fatal("stale before the switch")
	}
	if _, e := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: sid, Profile: "other"}); e != nil {
		t.Fatal(e)
	}
	if h, ok := s.live.LookupSession(sid); ok {
		h.ClearRefresh()
	}
	if !s.Stale(sid) {
		t.Fatal("the box that has not started since the switch is not stale")
	}
	s.boxes = &inspectHost{found: true, status: box.ContainerStatus{Running: true, Handoff: strconv.FormatInt(launchGen(t, s, sid), 10)}}
	if _, p := s.BoxHello(ctx, boxCaller(sid), contract.BoxHelloRequest{CanHandoff: true, LaunchGen: launchGen(t, s, sid)}); p != nil {
		t.Fatal(p)
	}
	if s.Stale(sid) {
		t.Fatal("stale after the box started")
	}
}

// launchGen is the handoff generation a container made now for the session would carry, which the box reports in its hello.
func launchGen(t *testing.T, s *Service, sid contract.SessionID) int64 {
	t.Helper()
	session, err := s.store.Session(t.Context(), sid)
	if err != nil {
		t.Fatal(err)
	}
	return session.HandoffGen
}

// A box made before the switch says hello late, with the old launch generation: the fence holds, so it takes no turn.
func TestLateHelloFromTheOldContainerKeepsTheFence(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	sid := legacySession(t, s, room, "late")
	readySession(t, s, sid)
	if _, e := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: sid, Profile: "other"}); e != nil {
		t.Fatal(e)
	}
	if _, p := s.BoxHello(ctx, boxCaller(sid), contract.BoxHelloRequest{CanHandoff: true}); p == nil {
		t.Fatal(p)
	}
	if !s.Stale(sid) {
		t.Fatal("the old container is not stale")
	}
}

// The harness of a turn is the one of the box it was dispatched on, so removing the profile it ran on while it ends, after the
// session moved to Pi, does not send its quota reset into Pi's ladder.
func TestRunningAgyTurnKeepsItsHarnessWhenItsProfileIsRemoved(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	sid := legacySession(t, s, room, "gone")
	readySession(t, s, sid)
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE boxes SET harness='agy' WHERE session=?", sid)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// The open turn predates retirement; an agy box cannot take one now.
	sqlExec(t, s.store, "UPDATE boxes SET harness='pig' WHERE session=?", sid)
	openTurn(t, s, ctx, room, sid, "t1")
	sqlExec(t, s.store, "UPDATE boxes SET harness='agy' WHERE session=?", sid)
	sqlExec(t, s.store, "UPDATE turns SET harness='agy' WHERE session=?", sid)
	if _, e := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: sid, Profile: "other"}); e != nil {
		t.Fatal(e)
	}
	if _, e := s.ProfileRemove(ctx, owner, contract.ProfileRemoveRequest{Name: "gem"}); e != nil {
		t.Fatal(e)
	}
	if _, p := s.TurnOutput(ctx, boxCaller(sid), contract.TurnOutputRequest{Turn: "t1", Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed, ModelRetryAfterSeconds: 7}); p != nil {
		t.Fatal(p)
	}
	var retries int
	if err := s.store.Read().QueryRowContext(ctx, "SELECT model_retries FROM sessions WHERE id=?", sid).Scan(&retries); err != nil || retries != 0 {
		t.Fatalf("retries %d: %v", retries, err)
	}
}

// A box still starting that was made before the switch is refused its hello, so it gets no initialize of the new harness and no
// startup time, and its stop is requested for a replacement made with the new layout.
func TestStartingBoxMadeBeforeTheSwitchIsRefusedAndStopped(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	sid := legacySession(t, s, room, "old-layout")
	readySession(t, s, sid)
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE boxes SET state='starting' WHERE session=?", sid)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, e := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: sid, Profile: "other"}); e != nil {
		t.Fatal(e)
	}
	hello, p := s.BoxHello(ctx, boxCaller(sid), contract.BoxHelloRequest{CanHandoff: true, WaitForChannel: true})
	if p == nil || p.Code != contract.ErrConflict || hello.Agy != nil {
		t.Fatalf("hello = %+v, %v", hello, p)
	}
	session, err := s.store.Session(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	box, err := s.store.Box(ctx, session.Box)
	if err != nil {
		t.Fatal(err)
	}
	var want string
	if err := s.store.Read().QueryRowContext(ctx, "SELECT want FROM boxes WHERE id=?", box.ID).Scan(&want); err != nil {
		t.Fatal(err)
	}
	if want != "stop" {
		t.Fatalf("box want %q", want)
	}
}

// A profile edit takes the registry's write lock for its check, so it waits for an assignment that holds the read lock from its
// decision to its commit; the assignment cannot decide on a definition the edit changes before it commits.
func TestProfileEditWaitsForAnAssignmentInFlight(t *testing.T) {
	config, err := loadAgyProfiles(t, agyProfilesJSON)
	if err != nil {
		t.Fatal(err)
	}
	inside, release, done := make(chan struct{}), make(chan struct{}), make(chan *contract.Error)
	go (&Service{profiles: config}).withProfile("test", func(profileView, conversationProfile) *contract.Error {
		close(inside)
		<-release
		return nil
	})
	<-inside
	go func() {
		done <- config.update("test", &profile{Provider: "google", Model: "gemini-3.8-flash", AllowedModels: []string{"gemini-3.8-flash"}, Thinking: "low", MaxConcurrent: 1, Harness: contract.HarnessAgy}, false, func(map[contract.ProfileName]profile) *contract.Error { return nil })
	}()
	select {
	case <-done:
		t.Fatal("the edit committed while an assignment was in flight")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if problem := <-done; problem != nil {
		t.Fatal(problem)
	}
	if config.Harness("test") != contract.HarnessAgy {
		t.Fatal("the edit did not apply")
	}
}

// A profile edit queued behind an assignment must not hang it: the assignment reads harnesses through the lock it holds, and a second
// read lock would block behind the queued writer, which waits for the assignment.
func TestHarnessReadUnderTheHeldLockCompletesWithAnEditQueued(t *testing.T) {
	config, err := loadAgyProfiles(t, agyProfilesJSON)
	if err != nil {
		t.Fatal(err)
	}
	finished, edited := make(chan contract.Harness, 1), make(chan struct{})
	go func() {
		(&Service{profiles: config}).withProfile("gem", func(view profileView, _ conversationProfile) *contract.Error {
			queued := make(chan struct{})
			go func() {
				close(queued)
				config.update("other", &profile{Provider: "openai", Model: "m", AllowedModels: []string{"m"}, Thinking: "low", Harness: contract.HarnessPig}, false, func(map[contract.ProfileName]profile) *contract.Error { return nil })
				close(edited)
			}()
			<-queued
			time.Sleep(100 * time.Millisecond)
			other, err := view("other")
			if err != nil {
				t.Error(err)
			}
			finished <- other.Harness
			return nil
		})
	}()
	select {
	case h := <-finished:
		if h != contract.HarnessPig {
			t.Fatalf("harness %q", h)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: a harness read under the held lock blocked behind a queued edit")
	}
	// The edit writes the profile file in the test's folder, so it must be done before the folder goes.
	<-edited
}

// The launch generation is compared in the write that would extend the startup, so a switch that commits after the hello read the
// session still stops the old container instead of giving it startup time.
func TestStartupWriteComparesTheLaunchGeneration(t *testing.T) {
	s, room, _, owner := agySetup(t)
	ctx := t.Context()
	sid := legacySession(t, s, room, "race")
	readySession(t, s, sid)
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE boxes SET state='starting' WHERE session=?", sid)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before, err := s.store.Session(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	// The hello read the session above; the switch commits now.
	if _, e := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: sid, Profile: "other"}); e != nil {
		t.Fatal(e)
	}
	current, err := s.store.Box(ctx, before.Box)
	if err != nil {
		t.Fatal(err)
	}
	event, err := s.engineEvent(before.Room, contract.BoxChanged{})
	if err != nil {
		t.Fatal(err)
	}
	obsolete, err := s.store.BeginSessionStartup(ctx, current, before.HandoffGen, event)
	if err != nil || !obsolete {
		t.Fatalf("obsolete=%v err=%v", obsolete, err)
	}
	var want string
	var due int64
	if err := s.store.Read().QueryRowContext(ctx, "SELECT want,due_at FROM boxes WHERE id=?", current.ID).Scan(&want, &due); err != nil {
		t.Fatal(err)
	}
	if want != "stop" || due >= event.Time.Add(box.SessionStartupBudget).UnixMilli() {
		t.Fatalf("want %q due %d: the obsolete launch was given startup time", want, due)
	}
}

func TestRunningPigTurnKeepsItsChannelAfterRefusedSwitchToAgy(t *testing.T) {
	for _, command := range []string{"steer", "stop", "stop after reconnect"} {
		t.Run(command, func(t *testing.T) {
			s, room, _, owner := agySetup(t)
			ctx := t.Context()
			sid := startOn(t, s, room, "running", "other", "hermeslab")
			readySession(t, s, sid)
			connect := func() <-chan contract.BoxMessage {
				t.Helper()
				channelCtx, cancel := context.WithCancel(ctx)
				messages, problem := s.BoxChannel(contract.WithComputeCoreReady(channelCtx, true), boxCaller(sid), "same-agent")
				if problem != nil {
					cancel()
					t.Fatal(problem)
				}
				t.Cleanup(func() {
					cancel()
					for range messages {
					}
				})
				return messages
			}
			messages := connect()
			post := func(text string) contract.PostResponse {
				t.Helper()
				sent, problem := s.Post(ctx, owner, contract.PostRequest{Room: room, Home: contract.Conversation{Kind: contract.ConversationDM, Session: sid}, Text: text})
				if problem != nil {
					t.Fatal(problem)
				}
				return sent
			}
			next := func() contract.BoxMessageBody {
				t.Helper()
				select {
				case message, ok := <-messages:
					if !ok {
						t.Fatal("box channel closed")
					}
					return message.Body
				case <-time.After(2 * time.Second):
					t.Fatal("box channel delivered no message")
					return nil
				}
			}
			post("start work")
			start, ok := next().(contract.TurnStart)
			if !ok || start.Model.ID != "m" {
				t.Fatalf("expected PiG turn, got %+v", start)
			}
			if _, problem := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: sid, Profile: "gem"}); problem == nil || problem.Message != contract.AgyLegacyRetired {
				t.Fatal(problem)
			}
			if command == "stop after reconnect" {
				messages = connect()
				replay, ok := next().(contract.TurnStart)
				if !ok || replay.Turn != start.Turn || replay.Model.ID != start.Model.ID {
					t.Fatalf("expected the PiG turn to replay without changing model, got %+v", replay)
				}
			}
			if command == "steer" {
				sent := post("steer the current turn")
				steer, ok := next().(contract.TurnSteer)
				if !ok || steer.Input.Delivery != contract.DeliverySeq(sent.Seq) {
					t.Fatalf("expected steer for delivery %d, got %+v", sent.Seq, steer)
				}
			} else {
				result, problem := s.SessionStop(ctx, owner, contract.SessionStopRequest{Session: sid})
				if problem != nil || !result.Stopping {
					t.Fatalf("stop = %+v: %v", result, problem)
				}
				stop, ok := next().(contract.TurnStop)
				if !ok || stop.Turn != start.Turn {
					t.Fatalf("expected stop for %s, got %+v", start.Turn, stop)
				}
			}
		})
	}
}

func TestRetiredAgyLaunchHoldsUntilPiGHandoff(t *testing.T) {
	for _, tc := range []struct{ name, state, want string }{
		{"pending wake", "stopped", "stop"}, {"open child", "stopped", "stop"}, {"outstanding run", "stopped", "run"}, {"pending", "pending", "run"}, {"creating", "creating", "run"}, {"starting", "starting", "run"}, {"profile before hello", "pending", "run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, room, _, owner := agySetup(t)
			ctx := t.Context()
			sid := legacySession(t, s, room, "retired")
			host := &inspectHost{status: box.ContainerStatus{StaleLayout: true}, found: true}
			if tc.state == "stopped" {
				sqlExec(t, s.store, "UPDATE boxes SET image='image',host='hermeslab' WHERE session=?", sid)
				s.boxes = host
				resetLifecycle(s)
			}
			sqlExec(t, s.store, "UPDATE boxes SET state=?,want=?,can_handoff=1 WHERE session=?", tc.state, tc.want, sid)
			if tc.name == "profile before hello" {
				sqlExec(t, s.store, "UPDATE boxes SET harness='',agy=0 WHERE session=?", sid)
			}
			if tc.name == "pending wake" {
				wakeSession(t, s, ctx, room, sid)
				sqlExec(t, s.store, "UPDATE boxes SET want='stop' WHERE session=?", sid)
			} else if tc.name == "open child" {
				if _, p := s.SessionStart(ctx, owner, contract.SessionStartRequest{Room: room, Parent: sid, Name: "child", Profile: "other", Goal: "Do the work"}); p != nil {
					t.Fatal(p)
				}
			} else {
				wakeSession(t, s, ctx, room, sid)
			}
			for range 2 {
				passLifecycle(t, s, ctx)
			}
			if host.inspections != 0 || rows(t, s.store, "SELECT count(*) FROM boxes WHERE session=? AND state=? AND want=?", sid, tc.state, tc.want) != 1 {
				t.Fatalf("admitted retired box: %v", stateOf(t, s, ctx, sid))
			}
			if tc.name == "pending wake" || tc.name == "open child" || tc.name == "outstanding run" {
				if _, p := s.SessionSetProfile(ctx, owner, contract.SessionSetProfileRequest{Session: sid, Profile: "other"}); p != nil {
					t.Fatal(p)
				}
				passLifecycle(t, s, ctx)
				if state := stateOf(t, s, ctx, sid); state != contract.BoxStarting || host.inspections != 1 {
					t.Fatal("PiG handoff blocked", state, host.inspections)
				}
				gen := launchGen(t, s, sid)
				host.status = box.ContainerStatus{Running: true, Handoff: strconv.FormatInt(gen, 10)}
				if hello, p := s.BoxHello(ctx, boxCaller(sid), contract.BoxHelloRequest{CanHandoff: true, LaunchGen: gen}); p != nil || hello.Harness != contract.HarnessPig {
					t.Fatal(hello, p)
				}
			}
		})
	}
}

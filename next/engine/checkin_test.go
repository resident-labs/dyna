package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/room"
)

// treeRig is a real store and service with a clock the test moves: root, a lead under it, and a child under the lead
// started for one goal. Nobody has a list, so each test adds only what it is about.
type treeRig struct {
	t                 *testing.T
	s                 *Service
	st                *store.Store
	dir               string
	ctx               context.Context
	clock             *atomic.Int64
	room              contract.RoomID
	root, lead, child contract.SessionID
	turns             int
}

var ownerCaller = contract.Principal{Kind: contract.PrincipalOwner}

func newTreeRig(t *testing.T) *treeRig {
	t.Helper()
	r := &treeRig{t: t, dir: t.TempDir(), ctx: context.Background(), clock: &atomic.Int64{}}
	r.clock.Store(time.Unix(100000, 0).UnixMilli())
	r.open()
	t.Cleanup(func() {
		if err := r.st.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := r.st.AddHost(r.ctx, box.Host{Name: "host", State: box.HostReady, CPUs: 32, MemBytes: 64 * box.GiB, DiskBytes: 100 * box.GiB, CheckedAt: r.now()}); err != nil {
		t.Fatal(err)
	}
	created, e := r.s.RoomCreate(r.ctx, ownerCaller, contract.RoomCreateRequest{Name: "room", RootProfile: "test"})
	if e != nil {
		t.Fatal(e)
	}
	r.room = created.Room
	lead, e := r.s.SessionStart(r.ctx, ownerCaller, contract.SessionStartRequest{Room: r.room, Name: "lead", Profile: "test", Brief: "lead the work"})
	if e != nil {
		t.Fatal(e)
	}
	child, e := r.s.SessionStart(r.ctx, asSession(lead.Session), contract.SessionStartRequest{Room: r.room, Name: "child", Profile: "test", Goal: "ship the port", DoneWhen: "the port is merged"})
	if e != nil {
		t.Fatal(e)
	}
	r.lead, r.child = lead.Session, child.Session
	if err := r.st.Read().QueryRowContext(r.ctx, "SELECT parent FROM sessions WHERE id=?", r.lead).Scan(&r.root); err != nil {
		t.Fatal(err)
	}
	r.exec("UPDATE boxes SET state='ready',want='run'")
	r.turn(r.lead, "started the child")
	return r
}

func (r *treeRig) open() {
	r.t.Helper()
	st, err := store.Open(r.dir)
	if err != nil {
		r.t.Fatal(err)
	}
	r.st = st
	r.s = New(st, fakeBoxes{}, fakeProfiles{}, r.now)
	r.s.providerGate.legacyFixture = true
}

// restart is an engine restart: the store closes, and a new service opens the same folder.
func (r *treeRig) restart() {
	r.t.Helper()
	if err := r.st.Close(); err != nil {
		r.t.Fatal(err)
	}
	r.open()
}

func (r *treeRig) now() time.Time { return time.UnixMilli(r.clock.Load()) }

func (r *treeRig) advance(d time.Duration) { r.clock.Add(d.Milliseconds()) }

func (r *treeRig) exec(query string, args ...any) {
	r.t.Helper()
	if err := r.st.Write(r.ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.ctx, query, args...)
		return err
	}); err != nil {
		r.t.Fatal(err)
	}
}

// begin dispatches a session's waiting inputs into a new turn, which stays open.
func (r *treeRig) begin(session contract.SessionID) contract.TurnID {
	r.t.Helper()
	if deadline, err := r.st.InputBatchDeadline(r.ctx, session); err != nil {
		r.t.Fatal(err)
	} else if deadline.After(r.now()) {
		r.advance(deadline.Sub(r.now()))
	}
	r.turns++
	id := contract.TurnID("turn_" + string(rune('a'+r.turns)))
	started, err := r.s.event(r.room, contract.Principal{Kind: contract.PrincipalEngine}, contract.TurnStarted{})
	if err != nil {
		r.t.Fatal(err)
	}
	d, err := r.st.DispatchConversation(r.ctx, session, id, started, false, false, store.ConversationPlan{})
	active := d.Turn
	if err != nil || active != id {
		r.t.Fatalf("dispatch of %s: %q, %v", session, active, err)
	}
	return id
}

func (r *treeRig) end(session contract.SessionID, turn contract.TurnID, outcome contract.TurnOutcome, cause contract.FailureCause, final string) {
	r.t.Helper()
	request := contract.TurnOutputRequest{Turn: turn, Outcome: outcome, Cause: cause, Final: final}
	if outcome == contract.TurnFailed {
		request.Error = "the turn broke"
	}
	if _, e := r.s.TurnOutput(r.ctx, asSession(session), request); e != nil {
		r.t.Fatal(e)
	}
}

// turn runs one completed turn over whatever waits for the session.
func (r *treeRig) turn(session contract.SessionID, final string) {
	r.t.Helper()
	r.end(session, r.begin(session), contract.TurnCompleted, "", final)
}

// notice gives a session an engine notice that owes no reply, as a finished job would.
func (r *treeRig) notice(session contract.SessionID) {
	r.t.Helper()
	event, err := r.s.event(r.room, contract.Principal{Kind: contract.PrincipalEngine}, contract.ShellJobEnded{Session: session, Job: "job_1"})
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.st.Post(r.ctx, event, []contract.Delivery{{To: asSession(session), Surface: contract.SurfaceEngine, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}, Wake: true}}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *treeRig) pass() {
	r.t.Helper()
	if err := r.s.FailureNotices(r.ctx); err != nil {
		r.t.Fatal(err)
	}
	if err := r.s.Checkins(r.ctx); err != nil {
		r.t.Fatal(err)
	}
}

func eventBodies[T any](r *treeRig, kind contract.EventType, to contract.SessionID) []T {
	r.t.Helper()
	rows, err := r.st.Read().QueryContext(r.ctx, "SELECT e.body FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_kind='session' AND d.to_id=? AND e.type=? ORDER BY d.seq", to, kind)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var data []byte
		var body T
		if err := rows.Scan(&data); err != nil {
			r.t.Fatal(err)
		}
		if err := json.Unmarshal(data, &body); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, body)
	}
	return out
}

func (r *treeRig) failures(to contract.SessionID) []contract.SessionFailed {
	r.t.Helper()
	return eventBodies[contract.SessionFailed](r, "session.failed", to)
}

// todo writes a session's list, given as "state text" or "waiting text: reason".
func (r *treeRig) todo(session contract.SessionID, steps ...string) {
	r.t.Helper()
	var list []contract.TodoStep
	for _, step := range steps {
		state, text, _ := strings.Cut(step, " ")
		text, reason, _ := strings.Cut(text, ": ")
		list = append(list, contract.TodoStep{Text: text, State: contract.TodoState(state), For: reason})
	}
	if _, e := r.s.TodoSet(r.ctx, asSession(session), contract.TodoSetRequest{Steps: list}); e != nil {
		r.t.Fatal(e)
	}
}

// told lists what Dyna itself wrote to a session.
func (r *treeRig) told(session contract.SessionID) []string {
	r.t.Helper()
	var texts []string
	for _, notice := range eventBodies[contract.SessionNotice](r, "session.notice", session) {
		texts = append(texts, notice.Text)
	}
	return texts
}

func (r *treeRig) wantTold(session contract.SessionID, want ...string) {
	r.t.Helper()
	if got := r.told(session); !slices.Equal(got, want) {
		r.t.Fatalf("told %q, want %q", got, want)
	}
}

// askAs has a session ask the owner.
func (r *treeRig) askAs(session contract.SessionID, blocked bool) {
	r.t.Helper()
	grantAsk(r.t, r.s, r.ctx, r.room, session)
	if _, e := r.s.QuestionAsk(r.ctx, asSession(session), contract.QuestionAskRequest{Text: "which one?", Meanwhile: "the next item", Blocked: blocked}); e != nil {
		r.t.Fatal(e)
	}
}

func TestSessionListTakesAParentName(t *testing.T) {
	r := newTreeRig(t)
	listed, e := r.s.SessionList(r.ctx, asSession(r.root), contract.SessionListRequest{Room: r.room, Parent: "lead"})
	if e != nil || len(listed.Sessions) != 1 || listed.Sessions[0].ID != r.child {
		t.Fatalf("children of lead %+v: %v", listed, e)
	}
	if _, e := r.s.SessionList(r.ctx, asSession(r.root), contract.SessionListRequest{Room: r.room, Parent: "nobody"}); e == nil || e.Code != contract.ErrNotFound {
		t.Fatalf("unknown parent: %v", e)
	}
}

const nudged = "You still have 2 open steps, “Run all tests” and “Open the PR”, and you're not waiting for anything. Keep going, or change the list."

func TestAnAgentThatStopsTooEarlyIsNudgedAndThenItsBossHears(t *testing.T) {
	r := newTreeRig(t)
	r.todo(r.child, "done Fix it", "doing Run all tests", "open Open the PR")
	r.turn(r.child, "working on it")
	r.pass()
	r.wantTold(r.child) // a job or a CI run gets a minute to show up
	r.turn(r.lead, "good")
	r.advance(room.TodoSettle)
	r.pass()
	r.wantTold(r.child, nudged)
	r.pass() // the nudge is on its way
	r.restart()
	r.todo(r.child, "done Fix it", "doing Run all tests", "open Open the PR") // the same list is no change
	r.turn(r.child, "still here")
	r.advance(room.TodoSettle)
	r.pass()
	r.pass()
	r.wantTold(r.child, nudged)
	r.wantTold(r.lead, "child stopped with 2 open steps, “Run all tests” and “Open the PR”, and nothing is running.")
	r.turn(r.lead, "noted")
	r.advance(24 * time.Hour)
	r.restart()
	r.pass()
	r.wantTold(r.child, nudged)
	if got := r.told(r.lead); len(got) != 1 {
		t.Fatalf("told again: %q", got)
	}
	r.wantTold(r.root)
}

// An agent that answers each nudge by rewriting its list would otherwise keep itself going for good.
func TestNudgesDoNotLoop(t *testing.T) {
	r := newTreeRig(t)
	r.turn(r.child, "started")
	r.turn(r.lead, "good")
	for i := range 10 {
		r.todo(r.child, "open Step "+string(rune('a'+i)))
		r.advance(room.TodoSettle)
		r.pass()
		if i < room.TodoNudges {
			r.turn(r.child, "")
		}
	}
	if got := r.told(r.child); len(got) != room.TodoNudges {
		t.Fatalf("%d nudges, want %d", len(got), room.TodoNudges)
	}
	if got := r.told(r.lead); len(got) == 0 {
		t.Fatal("its boss heard nothing")
	}
	r.turn(r.lead, "noted")
	if _, e := r.s.Post(r.ctx, asSession(r.lead), contract.PostRequest{Room: r.room, Text: "Please go on.", Mentions: []string{"child"}}); e != nil {
		t.Fatal(e)
	}
	r.turn(r.child, "ok")
	r.todo(r.child, "open One more")
	r.advance(room.TodoSettle)
	r.pass()
	if got := r.told(r.child); len(got) != room.TodoNudges+1 {
		t.Fatalf("%d nudges after somebody wrote, want %d", len(got), room.TodoNudges+1)
	}
}

func TestWaitingStepsReachTheBossTogether(t *testing.T) {
	r := newTreeRig(t)
	other, e := r.s.SessionStart(r.ctx, asSession(r.lead), contract.SessionStartRequest{Room: r.room, Name: "other", Profile: "test", Brief: "help"})
	if e != nil {
		t.Fatal(e)
	}
	r.exec("UPDATE boxes SET state='ready',want='run'")
	r.turn(r.child, "waiting")
	r.turn(r.lead, "good")
	r.todo(r.child, "waiting Run all tests: the CI runner is down", "open Open the PR")
	r.advance(5 * time.Minute)
	first := r.now()
	r.todo(other.Session, "waiting Read the log: access to the host")
	r.turn(other.Session, "waiting")
	r.turn(r.lead, "good")
	r.pass()
	r.wantTold(r.lead)
	r.advance(room.TodoWait - 5*time.Minute - r.now().Sub(first))
	r.pass()
	r.wantTold(r.lead, "child has been waiting for 30 minutes on “Run all tests”: the CI runner is down.\nother has been waiting for 25 minutes on “Read the log”: access to the host.")
	r.wantTold(r.child)
	r.turn(r.lead, "noted")
	r.advance(24 * time.Hour)
	r.pass()
	if got := r.told(r.lead); len(got) != 1 {
		t.Fatalf("told again: %q", got)
	}
}

func TestWhatDynaSeesRunningKeepsAnAgentAlone(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
		want bool // nudged
	}{
		{"nothing", "SELECT ?1", true},
		{"a job", "UPDATE sessions SET shell_jobs=1 WHERE id=?1", false},
		{"CI on its PR", "INSERT INTO pr_owners(repo,number,session,goal,approved_head,state,head,ci) VALUES('owner/repo',42,?1,'','','open','abc','pending')", false},
		{"a PR whose CI has ended", "INSERT INTO pr_owners(repo,number,session,goal,approved_head,state,head,ci) VALUES('owner/repo',42,?1,'','','open','abc','success')", true},
		{"a PR CI has not picked up yet", "INSERT INTO pr_owners(repo,number,session,goal,approved_head,state,head) VALUES('owner/repo',42,?1,'','','open','abc')", false},
		{"a question", "INSERT INTO questions(id,room,session,text,state,asked_at) SELECT 'q',room,id,'which one?','pending',0 FROM sessions WHERE id=?1", false},
		{"a stopped turn", "UPDATE turns SET outcome='stopped' WHERE session=?1", false},
		{"a paused room", "UPDATE rooms SET paused_at=1 WHERE id=(SELECT room FROM sessions WHERE id=?1)", false},
		{"a wake within the hour", "INSERT INTO subscriptions(id,scope,session,every_ms,wake_kind,wake_id,run_image,run_size,created_at,due_at) VALUES('sub','session',?1,1800000,'session',?1,'','',0,100001000)", false},
		{"a wake tomorrow", "INSERT INTO subscriptions(id,scope,session,every_ms,wake_kind,wake_id,run_image,run_size,created_at,due_at) VALUES('sub','session',?1,86400000,'session',?1,'','',0,186400000)", true},
		{"a list without open steps", "UPDATE todos SET steps='[{\"text\":\"a\",\"state\":\"done\"}]' WHERE session=?1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTreeRig(t)
			r.todo(r.child, "open Run all tests", "open Open the PR")
			r.turn(r.child, "")
			r.turn(r.lead, "good")
			r.exec(tc.sql, r.child)
			r.advance(room.TodoSettle)
			r.pass()
			if got := len(r.told(r.child)) == 1; got != tc.want {
				t.Fatalf("nudged %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAMessageThatIsBeingAnsweredCountsAsRunning(t *testing.T) {
	r := newTreeRig(t)
	r.turn(r.child, "started")
	r.turn(r.lead, "good")
	r.todo(r.root, "open Write the report")
	r.notice(r.root)
	r.turn(r.root, "")
	if _, e := r.s.Post(r.ctx, asSession(r.root), contract.PostRequest{Room: r.room, Text: "How far are you?", Mentions: []string{"lead"}}); e != nil {
		t.Fatal(e)
	}
	r.advance(room.TodoSettle)
	r.pass()
	r.wantTold(r.root) // the message is unread
	turn := r.begin(r.lead)
	r.advance(time.Minute)
	r.pass()
	r.wantTold(r.root) // and is being read
	r.end(r.lead, turn, contract.TurnCompleted, "", "")
	r.pass()
}

func TestAWorkingAgentBelowKeepsItsBossAloneUntilItHangs(t *testing.T) {
	r := newTreeRig(t)
	r.todo(r.lead, "open Put it together")
	r.notice(r.lead)
	r.turn(r.lead, "")
	turn := r.begin(r.child)
	r.todo(r.child, "doing Fix it")
	for range 6 {
		r.advance(20 * time.Minute)
		if _, e := r.s.TurnActivity(r.ctx, asSession(r.child), contract.TurnActivityRequest{Turn: turn, Label: "git push"}); e != nil {
			t.Fatal(e)
		}
		r.pass()
	}
	r.wantTold(r.lead)
	r.advance(room.CheckinHung + time.Minute)
	r.pass()
	if got := r.told(r.lead); len(got) != 1 || !strings.HasPrefix(got[0], "You still have 1 open step, “Put it together”,") {
		t.Fatalf("a hung turn below: %q", got)
	}
}

func TestALongTurnIsAskedForAListOnce(t *testing.T) {
	r := newTreeRig(t)
	turn := r.begin(r.child)
	for range 4 {
		r.advance(10 * time.Minute)
		if _, e := r.s.TurnActivity(r.ctx, asSession(r.child), contract.TurnActivityRequest{Turn: turn, Label: "go test"}); e != nil {
			t.Fatal(e)
		}
		r.pass()
	}
	r.wantTold(r.child, room.TodoAskText)
	var wakes int
	if err := r.st.Read().QueryRow("SELECT COUNT(*) FROM deliveries d JOIN events e ON e.seq=d.seq WHERE e.type='session.notice' AND d.wake=1").Scan(&wakes); err != nil || wakes != 0 {
		t.Fatalf("%d of them wake: %v", wakes, err)
	}
}

func TestAStepWaitsForTheUserOnlyWithAnOpenQuestion(t *testing.T) {
	r := newTreeRig(t)
	refused := func(session contract.SessionID) {
		t.Helper()
		steps := []contract.TodoStep{{Text: "a", State: contract.TodoOpen}, {Text: "b", State: contract.TodoWaiting, For: "@user"}}
		if _, e := r.s.TodoSet(r.ctx, asSession(session), contract.TodoSetRequest{Steps: steps}); e == nil || e.Code != contract.ErrInvalid || !strings.HasPrefix(e.Message, "step 2 waits for @user") {
			t.Errorf("want a refusal, got %v", e)
		}
	}
	refused(r.root)
	r.todo(r.root, "waiting b: @user's answer", "done c: @user")
	asked, e := r.s.QuestionAsk(r.ctx, asSession(r.root), contract.QuestionAskRequest{Text: "which one?", Meanwhile: "the next item"})
	if e != nil {
		t.Fatal(e)
	}
	r.todo(r.root, "waiting b: @user")
	refused(r.child) // someone else's question
	if _, e := r.s.QuestionAnswer(r.ctx, ownerCaller, contract.QuestionAnswerRequest{ID: asked.Question.ID, Text: "that one"}); e != nil {
		t.Fatal(e)
	}
	refused(r.root)
}

func TestAListOnlyNamesItsOwnAgentAndKeepsItsLimits(t *testing.T) {
	r := newTreeRig(t)
	for name, steps := range map[string][]contract.TodoStep{
		"a list has at most 12 steps":        slices.Repeat([]contract.TodoStep{{Text: "a", State: contract.TodoOpen}}, 13),
		"step 1 has no text":                 {{Text: " ", State: contract.TodoOpen}},
		"step 2 is longer than 50 words":     {{Text: "a", State: contract.TodoOpen}, {Text: strings.Repeat("a ", 51), State: contract.TodoOpen}},
		"step 1 is waiting; say in for what": {{Text: "a", State: contract.TodoWaiting}},
		"the state of step 1 must be open":   {{Text: "a", State: "blocked"}},
	} {
		if _, e := r.s.TodoSet(r.ctx, asSession(r.child), contract.TodoSetRequest{Steps: steps}); e == nil || e.Code != contract.ErrInvalid || !strings.HasPrefix(e.Message, name) {
			t.Errorf("%s: %v", name, e)
		}
	}
	if _, e := r.s.TodoSet(r.ctx, ownerCaller, contract.TodoSetRequest{}); e == nil || e.Code != contract.ErrForbidden {
		t.Errorf("the owner has no list: %v", e)
	}
	r.todo(r.child, "done Fix it", "waiting Open the PR: the CI run")
	section := func() string {
		got, e := r.s.ContextSnapshot(r.ctx, asSession(r.child), contract.ContextSnapshotRequest{Section: contract.ContextTodos})
		if e != nil {
			t.Fatal(e)
		}
		if len(got.Sections) == 0 {
			return ""
		}
		return got.Sections[0].Text
	}
	since := r.now().UTC().Format("Jan 2 15:04 UTC")
	want := "- [done] Fix it\n- [waiting since " + since + " for the CI run] Open the PR"
	if got := section(); got != want {
		t.Fatalf("section %q", got)
	}
	r.advance(time.Hour)
	r.todo(r.child, "done Fix it", "waiting Open the PR: the CI run")
	r.restart()
	if got := section(); got != want {
		t.Fatalf("after the same list and a restart: %q", got)
	}
	r.todo(r.child)
	if got := section(); got != "" {
		t.Fatalf("a cleared list: %q", got)
	}
}

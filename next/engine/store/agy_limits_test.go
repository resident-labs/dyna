package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// limitRig holds two agy sessions of one account (and a pig one) in a room, each with a ready box.
type limitRig struct {
	t      *testing.T
	ctx    context.Context
	dir    string
	s      *Store
	now    time.Time
	n      int
	kicked []contract.SessionID
}

func newLimitRig(t *testing.T) *limitRig {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := &limitRig{t: t, ctx: context.Background(), dir: dir, s: s, now: time.Unix(100000, 0)}
	s.SetWake(func(ids []contract.SessionID, _ []contract.Event) { r.kicked = append(r.kicked, ids...) })
	t.Cleanup(func() { s.Close() })
	_, err = s.writer.Exec(`INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('r','r',0,0,0);
 INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('a','r','a','p','open','',0),('b','r','b','p','open','',0),('pig','r','pig','p','open','',0);
 INSERT INTO boxes(id,session,image,size,state,reason,slice,created_at,updated_at,harness) VALUES('ba','a','','agent','ready','','',0,0,'agy'),('bb','b','','agent','ready','','',0,0,'agy'),('bp','pig','','agent','ready','','',0,0,'pig')`)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []contract.BoxID{"ba", "bb"} {
		if err := s.NoteBoxHello(r.ctx, id, contract.BoxHelloRequest{Workspace: "compute", Conversations: true, ComputeOnly: true}, ""); err != nil {
			t.Fatal(err)
		}
	}
	s.activateForTurn(t, contract.ProviderAgy, "main", r.now)
	return r
}

func (r *limitRig) post(session contract.SessionID) {
	r.t.Helper()
	r.n++
	event := contract.Event{ID: contract.EventID(fmt.Sprintf("post%d", r.n)), Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalOwner}, Body: contract.PostCreated{Text: "work"}}
	to := contract.Principal{Kind: contract.PrincipalSession, Session: session}
	if _, err := r.s.Post(r.ctx, event, []contract.Delivery{{To: to, Surface: contract.SurfaceSession, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}, Wake: true}}); err != nil {
		r.t.Fatal(err)
	}
}

// dispatch tries to start a turn for the session and says which turn it got, "" for none.
func (r *limitRig) dispatch(session contract.SessionID) contract.TurnID {
	r.t.Helper()
	r.n++
	id := contract.TurnID(fmt.Sprintf("turn%d", r.n))
	started := contract.Event{ID: contract.EventID(fmt.Sprintf("start%d", r.n)), Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: contract.TurnStarted{}}
	snap, err := r.s.ProviderActivations(r.ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	plan := ConversationPlan{Admission: Admission{Revision: snap.Revision}}
	if session != "pig" {
		plan.Admission.Activation = snap.Providers[contract.ProviderAgy].Activation
		plan.Binding = ConversationBinding{Harness: contract.HarnessAgy, Activation: plan.Admission.Activation}
	}
	d, err := r.s.DispatchConversation(r.ctx, session, id, started, false, false, plan)
	if err != nil {
		r.t.Fatal(err)
	}
	return d.Turn
}

// fail ends the turn on a usage limit that resets after seconds (none if 0), as the engine hands it over for the serving harness.
func (r *limitRig) fail(session contract.SessionID, turn contract.TurnID, seconds int64, agy bool) {
	r.t.Helper()
	r.n++
	principal := contract.Principal{Kind: contract.PrincipalSession, Session: session}
	ended := contract.Event{ID: contract.EventID(fmt.Sprintf("end%d", r.n)), Room: "r", Time: r.now, From: principal, Body: contract.TurnEnded{Session: session, Turn: turn, Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed}}
	output := contract.TurnOutputRequest{Turn: turn, Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed, ModelRetryAfterSeconds: seconds, OneWake: agy}
	if err := r.s.EndTurn(r.ctx, session, output, ended); err != nil {
		r.t.Fatal(err)
	}
}

func (r *limitRig) count(query string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.s.Read().QueryRowContext(r.ctx, query, args...).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *limitRig) retryAt(session contract.SessionID) int64 {
	r.t.Helper()
	var at int64
	if err := r.s.Read().QueryRowContext(r.ctx, "SELECT model_retry_at FROM sessions WHERE id=?", session).Scan(&at); err != nil {
		r.t.Fatal(err)
	}
	return at
}

func (r *limitRig) limit() int64 {
	r.t.Helper()
	var until int64
	err := r.s.Read().QueryRowContext(r.ctx, "SELECT until FROM agy_limits WHERE account='main'").Scan(&until)
	if err != nil {
		return 0
	}
	return until
}

func (r *limitRig) notify() {
	r.t.Helper()
	snapshot, err := r.s.ProviderActivations(r.ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	current := snapshot.Providers[contract.ProviderAgy].Activation
	if err := r.s.NotifyACPLimit(r.ctx, current, r.now, r.now.Add(2*time.Minute)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *limitRig) notices() []string {
	r.t.Helper()
	rows, err := r.s.Read().QueryContext(r.ctx, "SELECT json_extract(body,'$.text') FROM events WHERE type='notice.posted' ORDER BY seq")
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var all []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			r.t.Fatal(err)
		}
		all = append(all, text)
	}
	return all
}

// ownerPost and enginePost leave an input for the session, waking it, from the owner and from the engine.
func (r *limitRig) input(session contract.SessionID, from contract.Principal, wake bool) contract.DeliverySeq {
	r.t.Helper()
	r.n++
	event := contract.Event{ID: contract.EventID(fmt.Sprintf("input%d", r.n)), Room: "r", Time: r.now, From: from, Body: contract.PostCreated{Text: "work"}}
	to := contract.Principal{Kind: contract.PrincipalSession, Session: session}
	seq, err := r.s.Post(r.ctx, event, []contract.Delivery{{To: to, Surface: contract.SurfaceSession, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}, Wake: wake}})
	if err != nil {
		r.t.Fatal(err)
	}
	return contract.DeliverySeq(seq)
}

var (
	owner  = contract.Principal{Kind: contract.PrincipalOwner}
	engine = contract.Principal{Kind: contract.PrincipalEngine}
)

// limited puts the account under a limit through session a, as a real turn that ended on it would.
func (r *limitRig) limited(seconds int64) {
	r.t.Helper()
	r.post("a")
	r.fail("a", r.dispatch("a"), seconds, true)
}

// sweep runs the sweep that wakes retries, at the rig's time, and says which sessions it queued a dispatch for.
func (r *limitRig) sweep() []contract.SessionID {
	r.t.Helper()
	r.kicked = nil
	if err := r.s.WakeModelRetries(r.ctx, r.now); err != nil {
		r.t.Fatal(err)
	}
	return r.kicked
}

func (r *limitRig) wakes(session contract.SessionID) (wake1, wake0 int) {
	r.t.Helper()
	return r.count("SELECT count(*) FROM deliveries WHERE to_id=? AND state='pending' AND wake=1", session), r.count("SELECT count(*) FROM deliveries WHERE to_id=? AND state='pending' AND wake=0", session)
}

// A usage limit on one session holds every session of the account: they take no turn and nothing of theirs changes, the owner hears once,
// and at the reset the sweep deletes the row, queues a dispatch for the agy sessions, and the held input starts.
func TestAgyLimitHoldsEverySessionOfTheAccountUntilTheReset(t *testing.T) {
	r := newLimitRig(t)
	r.limited(3600)
	until := r.now.Add(time.Hour).UnixMilli()
	if got := r.limit(); got != until {
		t.Fatalf("limit %d, want %d", got, until)
	}
	seq := r.input("b", owner, true)
	if got := r.dispatch("b"); got != "" {
		t.Fatalf("b took turn %q under the limit", got)
	}
	if got := r.retryAt("b"); got != 0 {
		t.Fatalf("the gate wrote b's retry time: %d", got)
	}
	if w1, w0 := r.wakes("b"); w1 != 1 || w0 != 0 {
		t.Fatalf("b's input changed: wake1 %d wake0 %d", w1, w0)
	}
	r.notify()
	notices := r.notices()
	if len(notices) != 1 || !strings.Contains(notices[0], "Antigravity quota reached. This account resets at 04:46 UTC") {
		t.Fatalf("notices %q", notices)
	}
	r.input("b", owner, true)
	if got := r.dispatch("b"); got != "" {
		t.Fatalf("b took turn %q for a second input", got)
	}
	r.notify()
	if got := r.notices(); len(got) != 1 {
		t.Fatalf("notices repeated: %q", got)
	}
	r.now = r.now.Add(time.Hour - time.Second)
	if kicked := r.sweep(); len(kicked) != 0 || r.limit() == 0 {
		t.Fatalf("released before the reset: %v", kicked)
	}
	r.now = r.now.Add(time.Second)
	kicked := r.sweep()
	if r.limit() != 0 || !slices.Contains(kicked, "a") || !slices.Contains(kicked, "b") || slices.Contains(kicked, "pig") {
		t.Fatalf("release: row %d, kicked %v", r.limit(), kicked)
	}
	turn := r.dispatch("b")
	if turn == "" {
		t.Fatal("b did not start at the release")
	}
	var taken contract.DeliverySeq
	if err := r.s.Read().QueryRowContext(r.ctx, "SELECT MIN(seq) FROM deliveries WHERE to_id='b' AND turn=?", turn).Scan(&taken); err != nil || taken != seq {
		t.Fatalf("the turn took delivery %d, want the first input %d: %v", taken, seq, err)
	}
	if again := r.sweep(); len(again) != 0 {
		t.Fatalf("the release kicked twice: %v", again)
	}
}

// An owner's post keeps its wake through a Stop (which clears the retry time), so at the release, with no other event, the same post starts.
func TestAgyLimitOwnerPostThenStopStartsAtTheRelease(t *testing.T) {
	r := newLimitRig(t)
	r.limited(3600)
	seq := r.input("b", owner, true)
	if r.dispatch("b") != "" {
		t.Fatal("b started under the limit")
	}
	if _, _, err := r.s.RequestTurnStop(r.ctx, "b", r.now); err != nil {
		t.Fatal(err)
	}
	if w1, _ := r.wakes("b"); w1 != 1 {
		t.Fatalf("the stop cleared the owner's wake: %d", w1)
	}
	r.now = r.now.Add(time.Hour)
	if kicked := r.sweep(); !slices.Contains(kicked, "b") {
		t.Fatalf("b was not kicked: %v", kicked)
	}
	turn := r.dispatch("b")
	if turn == "" {
		t.Fatal("the owner's post did not start at the release")
	}
	var taken contract.DeliverySeq
	if err := r.s.Read().QueryRowContext(r.ctx, "SELECT seq FROM deliveries WHERE to_id='b' AND turn=?", turn).Scan(&taken); err != nil || taken != seq {
		t.Fatalf("the turn took delivery %d, want the owner's post %d: %v", taken, seq, err)
	}
}

// What a Stop cancelled stays cancelled across the release, and an input that never woke the session still does not.
func TestAgyLimitReleaseDoesNotRevive(t *testing.T) {
	r := newLimitRig(t)
	r.limited(3600)
	r.input("b", engine, true)
	if r.dispatch("b") != "" {
		t.Fatal("b started under the limit")
	}
	if _, _, err := r.s.RequestTurnStop(r.ctx, "b", r.now); err != nil {
		t.Fatal(err)
	}
	r.input("b", engine, false)
	r.now = r.now.Add(time.Hour)
	r.sweep()
	if w1, w0 := r.wakes("b"); w1 != 0 || w0 != 2 {
		t.Fatalf("after the release: wake1 %d wake0 %d", w1, w0)
	}
	if turn := r.dispatch("b"); turn != "" {
		t.Fatalf("b started on inputs that never woke it: %q", turn)
	}
}

// A held session is not failed to the check-in: its inputs wait, which reads as pending work.
func TestAgyLimitHeldSessionIsPendingNotFailed(t *testing.T) {
	r := newLimitRig(t)
	r.limited(3600)
	r.post("b")
	r.dispatch("b")
	err := r.s.Write(r.ctx, func(tx *sql.Tx) error {
		sessions, err := r.s.readCheckinRoom(r.ctx, tx, "r", time.Now())
		for _, s := range sessions {
			if s.ID == "b" && (!s.Wakes || s.Failure != "") {
				r.t.Fatalf("b: wakes %v, failure %q", s.Wakes, s.Failure)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// With no stated reset there is no row, as before, and the next session starts.
func TestAgyLimitWithNoStatedResetWritesNothing(t *testing.T) {
	r := newLimitRig(t)
	r.limited(0)
	if r.limit() != 0 || len(r.notices()) != 0 {
		t.Fatalf("a row or a notice without a reset: %d %q", r.limit(), r.notices())
	}
	r.post("b")
	if r.dispatch("b") == "" {
		t.Fatal("b did not start")
	}
}

// A second limit that resets sooner keeps the later reset, and the owner is not told again while one stands.
func TestAgyLimitKeepsTheLaterReset(t *testing.T) {
	r := newLimitRig(t)
	r.post("a")
	r.post("b")
	a, b := r.dispatch("a"), r.dispatch("b")
	r.fail("a", a, 7200, true)
	r.fail("b", b, 60, true)
	if got, want := r.limit(), r.now.Add(2*time.Hour).UnixMilli(); got != want {
		t.Fatalf("limit %d, want %d", got, want)
	}
	r.notify()
	if got := r.notices(); len(got) != 1 || !strings.Contains(got[0], "05:46 UTC") {
		t.Fatalf("notices %q", got)
	}
}

// A turn that is not served by agy writes no row, whatever it says of a reset.
func TestAgyLimitIsNotWrittenForAnotherHarness(t *testing.T) {
	r := newLimitRig(t)
	r.post("pig")
	r.fail("pig", r.dispatch("pig"), 3600, false)
	if r.limit() != 0 || len(r.notices()) != 0 {
		t.Fatalf("a row or a notice from a pig turn: %d %q", r.limit(), r.notices())
	}
}

// A row at its time holds nothing even before the sweep has released it, and a pig session is never held.
func TestAgyLimitPastItsTimeAndOtherHarnessesHoldNothing(t *testing.T) {
	r := newLimitRig(t)
	r.limited(60)
	r.post("pig")
	if r.dispatch("pig") == "" {
		t.Fatal("a pig session was held")
	}
	r.now = r.now.Add(time.Minute)
	r.post("b")
	if r.dispatch("b") == "" {
		t.Fatal("b was held past the reset")
	}
}

// The limit is in the store: an engine restart keeps it, and the sweep after the restart releases it.
func TestAgyLimitSurvivesARestartAndIsReleasedAfterIt(t *testing.T) {
	r := newLimitRig(t)
	r.limited(3600)
	if err := r.s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	r.s = s
	r.notify()
	r.notify()
	if len(r.notices()) != 1 {
		t.Fatal("missing or duplicate notice after reopen")
	}
	s.SetWake(func(ids []contract.SessionID, _ []contract.Event) { r.kicked = append(r.kicked, ids...) })
	t.Cleanup(func() { s.Close() })
	r.post("b")
	if got := r.dispatch("b"); got != "" {
		t.Fatalf("b took turn %q after a restart", got)
	}
	r.now = r.now.Add(time.Hour)
	if kicked := r.sweep(); !slices.Contains(kicked, "b") || r.limit() != 0 {
		t.Fatalf("the sweep after the restart: row %d, kicked %v", r.limit(), kicked)
	}
	if r.dispatch("b") == "" {
		t.Fatal("b did not start after the release")
	}
}

// The release starts no box itself: a stopped box with a waiting input starts through WakeStopped, which waits for a paused room's resume.
func TestAgyLimitReleaseLeavesAStoppedBoxInAPausedRoomStopped(t *testing.T) {
	r := newLimitRig(t)
	r.limited(3600)
	if _, err := r.s.writer.Exec("UPDATE boxes SET state='stopped',want='stop' WHERE session='b'; UPDATE rooms SET paused_at=1"); err != nil {
		t.Fatal(err)
	}
	r.input("b", owner, true)
	r.now = r.now.Add(time.Hour)
	r.sweep()
	if err := r.s.WakeStopped(r.ctx); err != nil {
		t.Fatal(err)
	}
	want := func(state string) {
		t.Helper()
		var got string
		if err := r.s.Read().QueryRowContext(r.ctx, "SELECT want FROM boxes WHERE session='b'").Scan(&got); err != nil || got != state {
			t.Fatalf("b's box wants %q, want %q: %v", got, state, err)
		}
	}
	want("stop")
	if _, err := r.s.writer.Exec("UPDATE rooms SET paused_at=NULL"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.WakeStopped(r.ctx); err != nil {
		t.Fatal(err)
	}
	want("run")
}

func TestAgyLimitMultiDayNoticeIncludesUTCDate(t *testing.T) {
	r := newLimitRig(t)
	// 100h from 1970-01-02 03:46:40 UTC is 1970-01-06 07:46:40 UTC.
	r.limited(100 * 3600)
	r.notify()
	notices := r.notices()
	if len(notices) != 1 || !strings.Contains(notices[0], "Jan 6, 07:46 UTC") {
		t.Fatalf("multi-day notice %q", notices)
	}
}

func TestClearAgyLimitLiftsGateReleasesRetriesAndWakesSessions(t *testing.T) {
	r := newLimitRig(t)
	if err := r.s.AddAgyAccount(r.ctx, "agy_one", "Personal", r.now); err != nil {
		t.Fatal(err)
	}
	// An abandoned host switch cannot hold a newly published runtime's quota wake.
	if _, err := r.s.writer.Exec(`INSERT OR REPLACE INTO agy_account(one,active,held,target) VALUES(1,'old',1,'abandoned')`); err != nil {
		t.Fatal(err)
	}
	r.s.activateForTurn(t, contract.ProviderAgy, "agy_one", r.now)
	r.limited(3600)
	limits, err := r.s.ACPLimits(r.ctx, r.now)
	if err != nil || len(limits) != 1 || limits["agy_one"].Until.IsZero() {
		t.Fatalf("AgyLimits: %v %v", limits, err)
	}
	r.input("b", owner, true)
	if got := r.dispatch("b"); got != "" {
		t.Fatalf("b dispatched under limit: %q", got)
	}
	r.kicked = nil
	if err := r.s.ClearACPLimit(r.ctx, "agy_one", r.now); err != nil {
		t.Fatal(err)
	}
	limits, err = r.s.ACPLimits(r.ctx, r.now)
	if err != nil || len(limits) != 0 {
		t.Fatalf("limit remained after clear: %v %v", limits, err)
	}
	if !slices.Contains(r.kicked, "a") || !slices.Contains(r.kicked, "b") || slices.Contains(r.kicked, "pig") {
		t.Fatalf("kicked after clear: %v", r.kicked)
	}
	// Session a's failed turn retry timer is now due immediately.
	if got := r.retryAt("a"); got != r.now.UnixMilli() {
		t.Fatalf("a retryAt %d, want %d", got, r.now.UnixMilli())
	}
	if got := r.dispatch("b"); got == "" {
		t.Fatal("b did not dispatch after ClearAgyLimit")
	}
}

func TestClearAgyLimitDoesNotReleaseAnotherAccountsWork(t *testing.T) {
	r := newLimitRig(t)
	current := r.s.activateForTurn(t, contract.ProviderAgy, "active", r.now)
	r.limited(3600)
	r.input("b", owner, true)
	if _, err := r.s.writer.Exec(`INSERT INTO agy_account(one,active) VALUES(1,'other'); INSERT INTO agy_limits(account,until) VALUES('other',?)`, r.now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	r.kicked = nil
	if err := r.s.ClearACPLimit(r.ctx, "other", r.now); err != nil {
		t.Fatal(err)
	}
	if limits, err := r.s.ACPLimits(r.ctx, r.now); err != nil || len(limits) != 1 || limits[current.Account].Until.IsZero() {
		t.Fatal(limits, err)
	}
	if len(r.kicked) != 0 || r.retryAt("a") <= r.now.UnixMilli() {
		t.Fatal("inactive account woke work", r.kicked)
	}
	if _, _, err := r.s.BeginLostRuntimeSwitch(r.ctx, current, r.now); err != nil {
		t.Fatal(err)
	}
	if err := r.s.ClearACPLimit(r.ctx, current.Account, r.now); err != nil {
		t.Fatal(err)
	}
	if len(r.kicked) != 0 || r.retryAt("a") <= r.now.UnixMilli() {
		t.Fatal("switching account woke work", r.kicked)
	}
}

// Quota follows an account through A→B→A, not the box or a particular
// worker generation. Only a new turn may use the newly admitted account.
func TestGovernedAgyQuotaFollowsTheServingAccount(t *testing.T) {
	for _, release := range []string{"deadline", "owner"} {
		t.Run(release, func(t *testing.T) {
			r := newLimitRig(t)
			activate := func(account contract.AccountID) {
				t.Helper()
				r.s.activateForTurn(t, contract.ProviderAgy, account, r.now)

			}
			dispatch := func(id contract.SessionID) SessionDispatch {
				t.Helper()
				snap, err := r.s.ProviderActivations(r.ctx)
				if err != nil {
					t.Fatal(err)
				}
				a := Admission{Activation: snap.Providers[contract.ProviderAgy].Activation, Revision: snap.Revision, Profile: "p"}
				r.n++
				started := contract.Event{ID: contract.EventID(fmt.Sprintf("start%d", r.n)), Room: "r", Time: r.now, From: engine, Body: contract.TurnStarted{}}
				d, err := r.s.DispatchConversation(r.ctx, id, contract.TurnID(fmt.Sprintf("turn%d", r.n)), started, false, false, ConversationPlan{Binding: ConversationBinding{Harness: contract.HarnessAgy, Activation: a.Activation}, Admission: a})
				if err != nil {
					t.Fatal(err)
				}
				return d
			}
			activate("A")
			r.post("a")
			first := dispatch("a")
			if first.Turn == "" {
				t.Fatal("missing A turn")
			}
			activate("B")
			r.fail("a", first.Turn, 3600, true)
			limits, err := r.s.ACPLimits(r.ctx, r.now)
			if err != nil || len(limits) != 1 || !limits["A"].Until.Equal(r.now.Add(time.Hour)) {
				t.Fatalf("late result transferred quota: %v %v", limits, err)
			}
			r.now = r.now.Add(time.Second)
			r.sweep()
			second := dispatch("a")
			if second.Turn == "" || second.Conversation.Activation.Account != "B" {
				t.Fatalf("B inherited A's quota: %+v", second)
			}
			activate("A")
			r.post("b")
			if d := dispatch("b"); d.Turn != "" || len(d.Inputs) != 0 {
				t.Fatalf("return to A bypassed quota: %+v", d)
			}
			r.kicked = nil
			if release == "deadline" {
				r.now = r.now.Add(time.Hour)
				r.sweep()
			} else {
				if err := r.s.ClearACPLimit(r.ctx, "A", r.now); err != nil {
					t.Fatal(err)
				}
			}
			if !slices.Contains(r.kicked, contract.SessionID("b")) {
				t.Fatalf("no wake on %s: %v", release, r.kicked)
			}
			fresh := dispatch("b")
			if fresh.Turn == "" || fresh.Conversation.Activation.Account != "A" || fresh.Conversation.Activation == first.Conversation.Activation {
				t.Fatalf("wrong activation on release: %+v", fresh)
			}
			r.fail("b", fresh.Turn, 3600, true)
			r.now = r.now.Add(time.Second)
			if err := r.s.ReleaseModelRetries(r.ctx, r.now); err != nil {
				t.Fatal(err)
			}
			if r.retryAt("b") <= r.now.UnixMilli() {
				t.Fatal("proxy retry released a governed agy reset")
			}
			if err := r.s.ClearACPLimit(r.ctx, "A", r.now); err != nil {
				t.Fatal(err)
			}
			if r.retryAt("b") > r.now.UnixMilli() {
				t.Fatal("clear did not release a governed agy reset")
			}
		})
	}
}

// An agy activation's publication makes the retries parked for the old account's limit due now when the new account has
// none of its own, and leaves the old account's limit as it was: A to B, then back to A, still finds A limited.
func TestAgyPublishReleasesRetriesParkedOnTheOldAccount(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("compute")
	activate := func(account contract.AccountID) ConversationBinding {
		t.Helper()
		return ConversationBinding{Harness: contract.HarnessAgy, Activation: r.s.activateForTurn(t, contract.ProviderAgy, account, r.now)}
	}
	a := activate("acct_a")
	r.owner("work")
	first, initial := r.dispatch("first", a, false)
	reset := r.now.Add(time.Hour)
	r.end(first.Turn, contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed, OneWake: true, ModelRetryAfterSeconds: 3600})
	r.now = r.now.Add(time.Minute)
	b := activate("acct_b")
	if err := r.s.WakeModelRetries(r.ctx, r.now); err != nil {
		t.Fatal(err)
	}
	second, work := r.dispatch("second", b, false)
	if len(work) != 1 || work[0].Seq != initial[0].Seq {
		t.Fatalf("wrong work on new account: %+v", work)
	}
	limits, err := r.s.ACPLimits(r.ctx, r.now)
	if err != nil || !limits["acct_a"].Until.Equal(reset) {
		t.Fatalf("the old account's limit changed: %v %v", limits, err)
	}
	// A still has its own limit. Returning must not accelerate B's retry.
	r.end(second.Turn, contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed, OneWake: true, ModelRetryAfterSeconds: 3600})
	activate("acct_a")
	var timer, due int64
	if err := r.s.Read().QueryRowContext(r.ctx, "SELECT model_retry_at,due FROM sessions JOIN model_retry_inputs ON session=id WHERE id='s'").Scan(&timer, &due); err != nil || timer != r.now.Add(time.Hour).UnixMilli() || due != timer {
		t.Fatalf("a limited account released the retry: %d %d %v", timer, due, err)
	}
}

const dropRoomWants = `ALTER TABLE rooms DROP COLUMN wants; ALTER TABLE sessions DROP COLUMN old_name; DROP TABLE todos; ALTER TABLE sessions DROP COLUMN soul; DROP TABLE vote_answers; DROP TABLE votes;`
const dropAgentResults = `ALTER TABLE agents DROP COLUMN result;
 ALTER TABLE agents DROP COLUMN dispatch_digest;`

const dropAfter163 = dropRoomWants + dropAgentResults + dropQuotaNotice
const dropQuotaNotice = `ALTER TABLE provider_activations DROP COLUMN quota_room;
 ALTER TABLE agy_limits DROP COLUMN notice_sent;
 ALTER TABLE agy_limits DROP COLUMN notice_room;
 ALTER TABLE agy_limits DROP COLUMN last_denial;
 ALTER TABLE agy_limits DROP COLUMN denied_at;`

func TestACPLimitMigrationPreservesAlreadyNotifiedHolds(t *testing.T) {
	dir := t.TempDir()
	old, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.writer.Exec(dropAfter163 + `INSERT INTO agy_limits VALUES('main',123456789); UPDATE meta SET value='163' WHERE key='schema_version'`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		limits, err := s.ACPLimits(t.Context(), time.Unix(1, 0))
		s.Close()
		if err != nil || limits["main"].Until.UnixMilli() != 123456789 || limits["main"].NoticePending {
			t.Fatal(limits, err)
		}
	}
}

func TestACPLimitNoticeCannotFollowOldAccountOrDeletedRoom(t *testing.T) {
	r := newLimitRig(t)
	r.limited(3600)
	r.s.activateForTurn(t, contract.ProviderAgy, "B", r.now)
	r.s.activateForTurn(t, contract.ProviderAgy, "main", r.now)
	r.notify()
	if len(r.notices()) != 0 || r.limit() == 0 {
		t.Fatal("old account brought back its notice or lost its hold")
	}
	if _, err := r.s.writer.Exec(`INSERT INTO rooms(id,name,created_at,cpus,mem_bytes,state) VALUES('gone','gone',0,0,0,'deleting');
 UPDATE agy_limits SET notice_room='gone'`); err != nil {
		t.Fatal(err)
	}
	if err := r.s.DeleteRoom(r.ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	r.notify()
	if len(r.notices()) != 0 || r.limit() == 0 {
		t.Fatal("deleting the room should cancel only its notice")
	}
}

func TestAgyLimitLateDenialFencesAnOlderRecoveryReading(t *testing.T) {
	r := newLimitRig(t)
	r.post("a")
	r.post("b")
	a, b := r.dispatch("a"), r.dispatch("b")
	r.fail("a", a, 3600, true)
	limits, err := r.s.ACPLimits(r.ctx, r.now)
	if err != nil {
		t.Fatal(err)
	}
	r.now = r.now.Add(5 * time.Minute)
	r.fail("b", b, 3300, true) // identical reset
	if err := r.s.RecoverAgyLimit(r.ctx, "main", limits["main"], r.now); err != nil {
		t.Fatal(err)
	}
	current, err := r.s.ACPLimits(r.ctx, r.now)
	if err != nil || current["main"].DeniedAt != limits["main"].DeniedAt || !current["main"].LastDenial.Equal(r.now) || r.limit() == 0 || r.retryAt("a") <= r.now.UnixMilli() {
		t.Fatal("old reading defeated a new denial", current, err)
	}
}

func TestAgyLimitOldTurnSettlingAfterReturnCannotNotify(t *testing.T) {
	r := newLimitRig(t)
	r.post("a")
	previous := r.dispatch("a")
	r.s.activateForTurn(t, contract.ProviderAgy, "B", r.now)
	r.s.activateForTurn(t, contract.ProviderAgy, "main", r.now)
	r.fail("a", previous, 3600, true)
	r.notify()
	if r.limit() == 0 || len(r.notices()) != 0 {
		t.Fatal("late result must hold the account without rearming its old notice")
	}
}

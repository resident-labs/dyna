package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/room"
)

type failureRig struct {
	t      *testing.T
	ctx    context.Context
	s      *Store
	now    time.Time
	events int
}

// newFailureRig holds a root, a lead under it and a worker under the lead, all with ready boxes.
func newFailureRig(t *testing.T) *failureRig {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	_, err = s.writer.Exec(`INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('r','r',0,0,0);
INSERT INTO sessions(id,room,name,parent,profile,state,goal,created_at) VALUES('root','r','root',NULL,'p','open','',0),('lead','r','lead','root','p','open','',0),('worker','r','worker','lead','p','open','',0);
INSERT INTO boxes(id,session,host,image,size,state,reason,slice,created_at,updated_at) VALUES('b-root','root',NULL,'','agent','ready','','',0,0),('b-lead','lead',NULL,'','agent','ready','','',0,0),('b-worker','worker',NULL,'','agent','ready','','',0,0);`)
	if err != nil {
		t.Fatal(err)
	}
	return &failureRig{t: t, ctx: context.Background(), s: s, now: time.Unix(100000, 0)}
}

// setBoxes moves boxes to a state now, as the reconciler does when a host drops out or comes back.
func (r *failureRig) setBoxes(state contract.BoxState, reason string, sessions ...contract.SessionID) {
	r.t.Helper()
	for _, id := range sessions {
		if _, err := r.s.writer.Exec("UPDATE boxes SET state=?,reason=?,updated_at=? WHERE session=?", state, reason, r.now.UnixMilli(), id); err != nil {
			r.t.Fatal(err)
		}
	}
}

// tick runs the failure pass the engine runs on its timer.
func (r *failureRig) tick() {
	r.t.Helper()
	err := r.s.SendFailureNotices(r.ctx, r.now, func(id contract.RoomID, body contract.EventBody) (contract.Event, error) {
		r.events++
		return contract.Event{ID: contract.EventID(fmt.Sprintf("ev_%d", r.events)), Room: id, Time: r.now, From: contract.Principal{Kind: contract.PrincipalEngine}, Body: body}, nil
	})
	if err != nil {
		r.t.Fatal(err)
	}
}

// notices returns each session.failed delivered to a session, as the session names it lists.
func (r *failureRig) notices(to contract.SessionID) [][]string {
	r.t.Helper()
	rows, err := r.s.Read().QueryContext(r.ctx, "SELECT e.body FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_kind='session' AND d.to_id=? AND e.type='session.failed' ORDER BY d.seq", to)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out [][]string
	for rows.Next() {
		var data []byte
		var body contract.SessionFailed
		if err := rows.Scan(&data); err != nil {
			r.t.Fatal(err)
		}
		if err := json.Unmarshal(data, &body); err != nil {
			r.t.Fatal(err)
		}
		var names []string
		for _, failure := range body.Failures {
			names = append(names, failure.Name)
		}
		out = append(out, names)
	}
	if err := rows.Err(); err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *failureRig) record(session contract.SessionID) string {
	r.t.Helper()
	var failure string
	err := r.s.Read().QueryRowContext(r.ctx, "SELECT failure FROM checkins WHERE session=?", session).Scan(&failure)
	if err == sql.ErrNoRows {
		return ""
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return failure
}

func (r *failureRig) advance(d time.Duration) { r.now = r.now.Add(d) }

// The live case: a host keeps dropping out and coming back, and every box on it goes lost and ready again each time. Root
// hears once, not once per drop.
func TestFlappingBoxesAreToldOnce(t *testing.T) {
	r := newFailureRig(t)
	r.setBoxes(contract.BoxLost, "host unreachable", "lead", "worker")
	r.advance(room.FailureLostWait)
	r.tick()
	if got := r.notices("root"); len(got) != 1 || len(got[0]) != 2 {
		t.Fatalf("first loss: %v", got)
	}
	for range 5 {
		r.advance(50 * time.Second)
		r.setBoxes(contract.BoxReady, "", "lead", "worker")
		for range 3 {
			r.advance(10 * time.Second)
			r.tick()
		}
		r.setBoxes(contract.BoxLost, "host unreachable", "lead", "worker")
		for range 3 {
			r.advance(10 * time.Second)
			r.tick()
		}
	}
	if got := r.notices("root"); len(got) != 1 {
		t.Fatalf("root heard %d notices for one failure: %v", len(got), got)
	}
	if got := r.notices("lead"); len(got) != 0 {
		t.Fatalf("lead heard of its worker: %v", got)
	}
}

// Coming back is not news either, even across many timer passes, and the record clears once the box has stayed up.
func TestRecoveryIsQuietAndSettles(t *testing.T) {
	r := newFailureRig(t)
	r.setBoxes(contract.BoxLost, "host unreachable", "worker")
	r.advance(room.FailureLostWait)
	r.tick()
	if got := r.notices("root"); len(got) != 1 {
		t.Fatalf("loss: %v", got)
	}
	r.advance(time.Minute)
	r.setBoxes(contract.BoxReady, "", "worker")
	for range 12 {
		r.advance(time.Minute)
		r.tick()
	}
	if got := len(r.notices("lead")) + len(r.notices("root")); got != 1 {
		t.Fatalf("a recovery sent notices: %d in all", got)
	}
	if got := r.record("worker"); got != "" {
		t.Fatalf("record after %s up: %q", room.FailureSettle, got)
	}
}

// A box that stayed up past room.FailureSettle and then fails again is a new failure, and root hears of it.
func TestNewFailureAfterRecoveryIsTold(t *testing.T) {
	r := newFailureRig(t)
	r.setBoxes(contract.BoxLost, "host unreachable", "worker")
	r.advance(room.FailureLostWait)
	r.tick()
	r.advance(time.Minute)
	r.setBoxes(contract.BoxReady, "", "worker")
	r.advance(room.FailureSettle - time.Second)
	r.tick()
	if got := r.record("worker"); got != room.FailureBox {
		t.Fatalf("record before the box settled: %q", got)
	}
	r.advance(time.Second)
	r.tick()
	if got := r.record("worker"); got != "" {
		t.Fatalf("record after the box settled: %q", got)
	}
	r.advance(10 * time.Minute)
	r.setBoxes(contract.BoxFailed, "container missing", "worker")
	r.tick()
	r.tick()
	if got := r.notices("root"); len(got) != 2 || got[1][0] != "worker" {
		t.Fatalf("root notices %v, want the first failure and the new one", got)
	}
}

func TestFailureNoticeWaitsThroughLostInspections(t *testing.T) {
	r, _ := newCreateRetryRig(t, nil)
	r.setBoxes(contract.BoxLost, "disconnected", "worker")
	r.advance(time.Minute)
	r.tick()
	r.setBoxes(contract.BoxReady, "", "worker")
	r.advance(time.Minute)
	r.tick()
	if r.events != 0 || r.record("worker") != "" {
		t.Fatal("brief disconnect reported")
	}
	r.setBoxes(contract.BoxLost, "disconnected", "worker")
	lost, err := r.s.Box(r.ctx, "b-worker")
	if err != nil {
		t.Fatal(err)
	}
	r.advance(time.Minute)
	if updated, err := r.s.SetBoxLifecycle(r.ctx, lost, lost, r.now.Add(time.Minute), 0, contract.Event{Time: r.now}); err != nil || !updated {
		t.Fatalf("inventory retry: %t, %v", updated, err)
	}
	r.advance(time.Minute - time.Millisecond)
	r.tick()
	if r.events != 0 {
		t.Fatal("reported before two minutes lost")
	}
	r.advance(time.Millisecond)
	r.tick()
	if got := r.notices("root"); len(got) != 1 || got[0][0] != "worker" {
		t.Fatalf("failure clock restarted by inspection: %v", got)
	}
}

func TestModelFailedNoticeDoesNotCopyRawError(t *testing.T) {
	r := newFailureRig(t)
	raw := `503 {"error":{"code":"auth_unavailable","message":"no auth available"}}`
	ended, err := json.Marshal(contract.TurnEnded{Session: "worker", Turn: "t", Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed, Error: raw})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.writer.Exec(`INSERT INTO turns(id,session,started_at,ended_at,outcome,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens) VALUES('t','worker',1,2,'failed','',0,0,0,0);
		INSERT INTO events(id,room,at,from_kind,from_id,type,body) VALUES('end','r',2,'session','worker','turn.ended',?)`, string(ended)); err != nil {
		t.Fatal(err)
	}
	r.tick()
	var data []byte
	if err := r.s.Read().QueryRow("SELECT e.body FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_id='lead' AND e.type='session.failed'").Scan(&data); err != nil {
		t.Fatal(err)
	}
	var notice contract.SessionFailed
	if err := json.Unmarshal(data, &notice); err != nil {
		t.Fatal(err)
	}
	if len(notice.Failures) != 1 || notice.Failures[0].Cause != contract.CauseModelFailed || notice.Failures[0].Reason != "" {
		t.Fatalf("failure metadata %+v", notice.Failures)
	}
	if strings.Contains(string(data), raw) {
		t.Fatalf("session.failed copied raw provider error: %s", data)
	}
	var stored []byte
	if err := r.s.Read().QueryRow("SELECT body FROM events WHERE id='end'").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	var endedBody contract.TurnEnded
	if err := json.Unmarshal(stored, &endedBody); err != nil {
		t.Fatal(err)
	}
	if endedBody.Error != raw {
		t.Fatalf("turn.ended lost raw provider error: %+v", endedBody)
	}
	text, err := room.RenderDelivery(notice)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "The provider could not complete that task. Switch to another model or another provider.") || strings.Contains(text, "auth_unavailable") {
		t.Fatalf("notice %q", text)
	}
}

func TestComputeHelpWakesRootOnce(t *testing.T) {
	r, _ := newCreateRetryRig(t, nil)
	sub := contract.Subscription{ID: "watch", Scope: contract.ScopeRoom, Room: "r", On: []contract.EventType{"session.failed"}, Wake: "root"}
	if err := r.s.AddSubscription(r.ctx, sub, r.now); err != nil {
		t.Fatal(err)
	}
	// A sleeping root should wake on the report itself, without waiting for a separate lifecycle pass.
	if _, err := r.s.writer.Exec("UPDATE boxes SET state='stopped',want='stop' WHERE session='root'"); err != nil {
		t.Fatal(err)
	}
	r.setBoxes(contract.BoxFailed, "private host diagnostics", "worker")
	r.tick()
	var wantRoot BoxWant
	if err := r.s.Read().QueryRow("SELECT want FROM boxes WHERE session='root'").Scan(&wantRoot); err != nil || wantRoot != WantRun {
		t.Fatalf("sleeping root was not woken: want=%q err=%v", wantRoot, err)
	}
	var body []byte
	if err := r.s.Read().QueryRow(`SELECT e.body FROM events e JOIN deliveries d ON d.seq=e.seq WHERE e.type='session.failed'
		AND e.from_kind='engine' AND d.surface='engine' AND d.to_id='root' AND d.wake=1 AND d.reply_kind='none'`).Scan(&body); err != nil {
		t.Fatal(err)
	}
	var notice contract.SessionFailed
	if err := json.Unmarshal(body, &notice); err != nil {
		t.Fatal(err)
	}
	want := contract.SessionFailure{Session: "worker", Name: "worker", Parent: "lead", BoxID: "b-worker", Host: "arch", Box: contract.BoxFailed}
	if notice.To != "root" || len(notice.Failures) != 1 || notice.Failures[0] != want {
		t.Fatalf("wrong compute help: %+v", notice)
	}
	if _, _, err := r.s.RequestTurnStop(r.ctx, "root", r.now); err != nil {
		t.Fatal(err)
	}
	// Restart between the stopped wake and the subscription dispatcher seeing the same event.
	dir := filepath.Dir(r.s.lock.Name())
	if err := r.s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	r.s = reopened
	t.Cleanup(func() { reopened.Close() })
	if _, err := r.s.DispatchEvents(r.ctx, 10); err != nil {
		t.Fatal(err)
	}
	// A late failed turn reply to lead must not clear the durable box marker.
	if err := r.s.Write(r.ctx, func(tx *sql.Tx) error { return markFailureTold(r.ctx, tx, "worker") }); err != nil {
		t.Fatal(err)
	}
	r.tick()
	var count, wakes int
	if err := r.s.Read().QueryRow(`SELECT count(*),sum(wake) FROM deliveries`).Scan(&count, &wakes); err != nil || count != 1 || wakes != 0 {
		t.Fatalf("after owner stop: deliveries=%d wakes=%d err=%v", count, wakes, err)
	}
}

func TestComputeHelpDefersUntilActionable(t *testing.T) {
	for _, tc := range []struct{ name, block, resume string }{
		{"paused", "UPDATE rooms SET paused_at=10", "UPDATE rooms SET paused_at=NULL"},
		{"root lost", "UPDATE boxes SET state='lost' WHERE session='root'", "UPDATE boxes SET state='ready' WHERE session='root'"},
		{"root failed", "UPDATE boxes SET state='failed' WHERE session='root'", "UPDATE boxes SET state='ready' WHERE session='root'"},
		{"root stopping", "UPDATE boxes SET want='stop' WHERE session='root'", "UPDATE boxes SET want='run' WHERE session='root'"},
		{"root closed", "UPDATE sessions SET closed_at=10 WHERE id='root'", ""},
		{"root discarded", "UPDATE boxes SET want='discard',state='stopped' WHERE session='root'", ""},
		{"worker stopping", "UPDATE boxes SET want='stop' WHERE session='worker'", ""},
		{"worker discarded", "UPDATE boxes SET want='discard' WHERE session='worker'", ""},
		{"worker closing", "UPDATE sessions SET state='closing' WHERE id='worker'", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFailureRig(t)
			r.setBoxes(contract.BoxFailed, "", "worker")
			if _, err := r.s.writer.Exec(tc.block); err != nil {
				t.Fatal(err)
			}
			r.advance(time.Hour)
			r.tick()
			if r.events != 0 || r.record("root") != "" || r.record("worker") != "" {
				t.Fatal("reported or marked told while blocked")
			}
			if tc.resume == "" {
				return
			}
			if _, err := r.s.writer.Exec(tc.resume); err != nil {
				t.Fatal(err)
			}
			r.tick()
			if got := r.notices("root"); len(got) != 1 || len(got[0]) != 1 || got[0][0] != "worker" {
				t.Fatalf("on resume: %v", got)
			}
		})
	}
}

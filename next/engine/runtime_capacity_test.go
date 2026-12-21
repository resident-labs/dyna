package engine

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

// An admitted turn restarting its worker is paced outside the line.
func TestRuntimeCapacityRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var retry runtimeAdmission
		for _, seconds := range []time.Duration{1, 2, 4, 8, 15, 15} {
			start := time.Now()
			if !retry.wait(t.Context()) {
				t.Fatal("unexpected cancellation")
			}
			if elapsed, limit := time.Since(start), seconds*time.Second; elapsed < 3*limit/4 || elapsed > limit {
				t.Fatalf("waited %v with a %v limit", elapsed, limit)
			}
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if retry.wait(ctx) || time.Since(start) != time.Millisecond {
			t.Fatal("cancellation did not interrupt retry")
		}
	})
}

// A full manager leaves one session retrying. More sessions, then a batch
// of agents arrive during the wait. A storage refusal keeps that session at
// the head while parked workers of either class get through in arrival order.
func TestRuntimeAdmissionLateArrivals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		disk  bool
		order []int
	}{
		{name: "alternate", order: []int{2, 0, 3, 1, 5, 4}},
		{name: "disk", disk: true, order: []int{0, 1, 2, 3, 4, 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var lines runtimeLines
				var head runtimeAdmission
				if lines.take(&head, 1, "", true) != startSlot {
					t.Fatal("first session did not get the head")
				}
				head.answered(providerhost.ErrCapacity, 0)
				keys := [...]string{"", "", "a", "b", "", "c"}
				var queued [len(keys)]runtimeAdmission
				join := func(i int) {
					t.Helper()
					if lines.take(&queued[i], 1, keys[i], false) != startLive {
						t.Fatalf("resume %d jumped the queue", i)
					}
				}
				for i := range 4 {
					join(i)
				}
				if !head.wait(t.Context()) || lines.take(&head, 1, "", true) != startSlot {
					t.Fatal("new arrivals displaced the head")
				}
				if tc.disk {
					head.answered(providerhost.ErrNoRoom, 0)
				} else {
					head.leave()
				}
				// More arrivals must not displace the chosen waiter, even when
				// it is a resume bypassing a disk-blocked head.
				join(4)
				join(5)
				ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
				defer cancel()
				for _, i := range tc.order {
					if !queued[i].wait(ctx) || lines.take(&queued[i], 1, keys[i], false) != startSlot {
						t.Fatalf("resume %d did not get the next slot immediately", i)
					}
					queued[i].leave()
				}
				head.leave()
			})
		})
	}
}

// Refuse admissions while full, before the first byte can be
// exchanged. Record every host command, including unsuccessful ones.
type capacityRuntime struct {
	fixtureRuntime
	full     atomic.Bool
	refusal  error
	attempts chan string
}

func (f *capacityRuntime) Serve(ctx context.Context, a private.Activation, id contract.SessionID, generation string, h http.Handler) error {
	return f.attach(ctx, "serve", a, id, generation, h)
}

func (f *capacityRuntime) Resume(ctx context.Context, a private.Activation, id contract.SessionID, generation string, h http.Handler) error {
	return f.attach(ctx, "resume", a, id, generation, h)
}

func (f *capacityRuntime) attach(ctx context.Context, command string, a private.Activation, id contract.SessionID, generation string, h http.Handler) error {
	full := f.full.Load()
	select {
	case f.attempts <- command:
	case <-ctx.Done():
		return ctx.Err()
	}
	if full {
		if f.refusal != nil {
			return f.refusal
		}
		return providerhost.ErrCapacity
	}
	return f.fixtureRuntime.Serve(ctx, a, id, generation, h)
}

func TestRuntimeCapacityAdmission(t *testing.T) {
	for _, tc := range []struct {
		name                                       string
		parked, stop, reconnect, interrupted, hold bool
		refusal                                    error
		waitLabel                                  string
	}{
		{name: "fresh"},
		{name: "memory", refusal: providerhost.ErrMemoryPressure, waitLabel: "Waiting for provider memory"},
		{name: "threads", refusal: providerhost.ErrTaskPressure, waitLabel: "Waiting for provider threads"},
		{name: "parked", parked: true},
		{name: "stop", stop: true},
		{name: "parked-stop-after-reconnect", parked: true, stop: true, reconnect: true},
		{name: "lost-after-start", interrupted: true, stop: true},
		{name: "hold-before-retry", hold: true},
		{name: "hold-at-reconnect", hold: true, reconnect: true},
		{name: "hold-after-start", hold: true, interrupted: true, reconnect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, room, _, owner := agySetup(t)
			s.now = time.Now
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			sid := startOn(t, s, room, "split", "other", "host")
			readySession(t, s, sid)
			caller := boxCaller(sid)
			activation := activateTestModel(t, s)
			if _, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}); p != nil {
				t.Fatal(p)
			}
			host := &capacityRuntime{refusal: tc.refusal, fixtureRuntime: fixtureRuntime{messages: make(chan contract.BoxMessage), disconnect: make(chan struct{})}, attempts: make(chan string, 8)}
			s.SetRuntime(ctx, ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
				return fixtureStream{messages: m, lost: lost}
			})
			box := newComputeBox(t, s, sid, "compute")
			connect := func() {
				t.Helper()
				compute, p := testChannel(t, s, ctx, caller)
				if p != nil {
					t.Fatal(p)
				}
				box.serve(ctx, compute)
			}
			connect()
			post := func(text string) {
				t.Helper()
				if _, p := s.Post(ctx, owner, contract.PostRequest{Room: room, Text: text, Mentions: []string{"split"}}); p != nil {
					t.Fatal(p)
				}
			}
			command := func(want string) {
				t.Helper()
				select {
				case got := <-host.attempts:
					if got != want {
						t.Fatalf("host: got %s want %s", got, want)
					}
				case <-ctx.Done():
					t.Fatalf("no %s: %v", want, ctx.Err())
				}
			}
			next := func() contract.BoxMessageBody {
				t.Helper()
				select {
				case m := <-host.messages:
					return m.Body
				case <-ctx.Done():
					t.Fatal(ctx.Err())
					return nil
				}
			}
			var first contract.TurnStart
			want := "serve"
			if tc.parked || tc.interrupted {
				post("first")
				command("serve")
				first = next().(contract.TurnStart)
				want = "resume"
				if tc.parked {
					binding := private.Conversation{Session: sid, Room: room, Generation: first.Conversation.Generation, Workspace: "compute", Model: first.Model, Activation: activation}
					if _, p := s.RuntimeTurnOutput(ctx, binding, contract.TurnOutputRequest{Turn: first.Turn, Model: first.Model.ID, Outcome: contract.TurnCompleted}); p != nil {
						t.Fatal(p)
					}
					handle, ok := s.lookupSession(sid)
					if !ok {
						t.Fatal("no session")
					}
					handle.DetachRuntime()
					handle.Unlock()
				}
			}
			host.full.Store(true)
			if tc.interrupted {
				select {
				case host.disconnect <- struct{}{}:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			} else {
				post("original task")
			}
			command(want)
			current, err := s.store.SessionConversation(ctx, sid)
			if err != nil {
				t.Fatal(err)
			}
			if first.Turn != "" && current.Generation != first.Conversation.Generation {
				t.Fatal("capacity replaced parked conversation")
			}
			var waitOrder uint64
			if tc.waitLabel == "" {
				tc.waitLabel = "Waiting for a provider slot"
			}
			if !tc.interrupted {
				waitFor(t, func() bool {
					activity, order, _ := s.live.Activity(sid)
					waitOrder = order
					return activity == (contract.TurnActivity{Session: sid, Turn: current.Turn, Kind: contract.ActivityModelWait, Label: tc.waitLabel})
				})
			}
			if tc.hold {
				storetest.Hold(t, s.store, activation)
			}
			if tc.reconnect {
				connect()
			}
			if tc.hold {
				waitFor(t, func() bool {
					c, err := s.store.SessionConversation(ctx, sid)
					return err == nil && c.Generation == ""
				})
				storetest.Activate(t, s.store, activation.Provider, activation.Account)
				host.full.Store(false)
				post("fresh wake")
				command("serve")
				start := next().(contract.TurnStart)
				if start.Conversation.Generation == current.Generation || len(start.Inputs) < 2 {
					t.Fatalf("did not fence held activation or recover input: %+v", start)
				}
				if tc.interrupted {
					if !strings.Contains(start.Inputs[0].Text, "outcome is unknown") {
						t.Fatalf("replayed an ambiguous task: %q", start.Inputs[0].Text)
					}
				} else if !strings.Contains(start.Inputs[0].Text, "original task") {
					t.Fatalf("lost unstarted task: %q", start.Inputs[0].Text)
				}
				return
			}
			if tc.stop {
				if tc.interrupted {
					host.full.Store(false)
				}
				if res, p := s.SessionStop(ctx, owner, contract.SessionStopRequest{Session: sid}); p != nil || !res.Stopping {
					t.Fatalf("stop: %+v %v", res, p)
				}
				if tc.interrupted {
					command("resume")
					if replay := next().(contract.TurnStart); replay.Turn != first.Turn || replay.Conversation.Generation != first.Conversation.Generation {
						t.Fatal("didn't resume the interrupted turn")
					}
					if stop := next().(contract.TurnStop); stop.Turn != first.Turn {
						t.Fatal("lost stop")
					}
					return
				}
				waitFor(t, func() bool { v, err := s.store.Session(ctx, sid); return err == nil && v.Turn == "" })
				events, err := s.store.Events(ctx, room, 0, 100, []contract.EventType{contract.TurnEnded{}.EventType()})
				if err != nil || len(events) == 0 {
					t.Fatalf("no end: %v", err)
				}
				if end := events[len(events)-1].Body.(contract.TurnEnded); end.Turn != current.Turn || end.Outcome != contract.TurnStopped || end.Cause != contract.CauseNotStarted {
					t.Fatalf("unexpected end: %+v", end)
				}
				select {
				case op := <-host.attempts:
					t.Fatalf("launched after stop: %s", op)
				default:
				}
				host.full.Store(false)
				post("resume task")
			} else {
				// Refuse again after a compute reconnect. The label still dates
				// from the first refusal, not from each subsequent attempt.
				connect()
				command(want)
				post("queued steer")
				host.full.Store(false)
			}
			command(want)
			start := next().(contract.TurnStart)
			if start.Conversation.Generation != current.Generation || !strings.Contains(start.Inputs[0].Text, "original task") {
				t.Fatalf("lost queued task: %+v", start)
			}
			if !tc.stop {
				if _, order, _ := s.live.Activity(sid); order != waitOrder {
					t.Fatal("published another wait on retry")
				}
				var active int64
				if err := s.store.Read().QueryRowContext(ctx, "SELECT active_at FROM turns WHERE id=?", start.Turn).Scan(&active); err != nil || active != 0 {
					t.Fatalf("capacity wait marked turn progress: %d %v", active, err)
				}
				if start.Turn != current.Turn {
					t.Fatal("retried with a new turn")
				}
				if steer := next().(contract.TurnSteer); !strings.Contains(steer.Input.Text, "queued steer") {
					t.Fatalf("lost steer: %+v", steer)
				}
			}
		})
	}
}

// Pause compute between committing a turn against the handoff hint and
// binding its transport. A replacement channel must decide from the actual
// link, not that hint or the turn most recently assigned to the link.
func TestRuntimeAdmissionOnHandoffLink(t *testing.T) {
	for _, mode := range []string{"detach", "reuse", "stop-before-reuse"} {
		t.Run(mode, func(t *testing.T) {
			s, room, _, owner := agySetup(t)
			s.now = time.Now
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			sid := startOn(t, s, room, "split", "other", "host")
			readySession(t, s, sid)
			caller := boxCaller(sid)
			activation := activateTestModel(t, s)
			if _, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}); p != nil {
				t.Fatal(p)
			}
			host := &capacityRuntime{fixtureRuntime: fixtureRuntime{messages: make(chan contract.BoxMessage)}, attempts: make(chan string, 8)}
			s.SetRuntime(ctx, ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
				return fixtureStream{messages: m, lost: lost}
			})
			box := newComputeBox(t, s, sid, "compute")
			connect := func() context.CancelFunc {
				t.Helper()
				compute, stop := context.WithCancel(ctx)
				ch, p := testChannel(t, s, compute, caller)
				if p != nil {
					stop()
					t.Fatal(p)
				}
				box.serve(compute, ch)
				t.Cleanup(stop)
				return stop
			}
			next := func() contract.BoxMessageBody {
				t.Helper()
				select {
				case m := <-host.messages:
					return m.Body
				case <-ctx.Done():
					t.Fatal(ctx.Err())
					return nil
				}
			}
			disconnect := connect()
			wakeSession(t, s, ctx, room, sid)
			first := next().(contract.TurnStart)
			if cmd := <-host.attempts; cmd != "serve" {
				t.Fatal(cmd)
			}
			binding := private.Conversation{Session: sid, Room: room, Workspace: "compute", Generation: first.Conversation.Generation, Model: first.Model, Activation: activation}
			if _, p := s.RuntimeTurnOutput(ctx, binding, contract.TurnOutputRequest{Turn: first.Turn, Model: first.Model.ID, Outcome: contract.TurnCompleted}); p != nil {
				t.Fatal(p)
			}
			disconnect()
			waitFor(t, func() bool { return !s.Connected(sid) })
			wakeSession(t, s, ctx, room, sid)
			started, err := s.engineEvent(room, contract.TurnStarted{})
			if err != nil {
				t.Fatal(err)
			}
			d, err := s.dispatchConversation(contract.WithComputeCoreReady(ctx, true), sid, "next", started, false, false, binding.Generation)
			if err != nil || d.Turn != "next" || d.Conversation.Generation != binding.Generation {
				t.Fatalf("dispatch: %+v %v", d, err)
			}
			handle, ok := s.lookupSession(sid)
			if !ok {
				t.Fatal("missing session")
			}
			if mode == "detach" {
				handle.DetachRuntime()
				host.full.Store(true)
			} else {
				// A replaced channel already selected this link for the new
				// turn but disappeared before its admission write.
				handle.AttachRuntime(ctx, binding.Activation.Generation, binding.Generation, binding.Workspace, d.Turn, func(context.Context, <-chan contract.BoxMessage, <-chan struct{}) error {
					t.Error("expected the original handoff link")
					return context.Canceled
				})
			}
			handle.Unlock()
			stop := func() {
				t.Helper()
				if res, p := s.SessionStop(ctx, owner, contract.SessionStopRequest{Session: sid}); p != nil || !res.Stopping {
					t.Fatalf("stop: %+v %v", res, p)
				}
			}
			if mode == "stop-before-reuse" {
				stop()
			}
			connect()
			if mode == "reuse" {
				if got := next().(contract.TurnStart); got.Turn != d.Turn {
					t.Fatal(got.Turn)
				}
				var pending bool
				if err := s.store.Read().QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM runtime_admissions WHERE turn=?)", d.Turn).Scan(&pending); err != nil || pending {
					t.Fatalf("delivered before admission: %v %v", pending, err)
				}
				stop()
				if got := next().(contract.TurnStop); got.Turn != d.Turn {
					t.Fatal(got.Turn)
				}
				return
			}
			if mode == "detach" {
				select {
				case cmd := <-host.attempts:
					if cmd != "resume" {
						t.Fatal(cmd)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				waitFor(t, func() bool {
					a, _, _ := s.live.Activity(sid)
					return a.Turn == d.Turn && a.Kind == contract.ActivityModelWait
				})
				connect()
				stop()
			}
			waitFor(t, func() bool { current, err := s.store.Session(ctx, sid); return err == nil && current.Turn == "" })
			select {
			case cmd := <-host.attempts:
				t.Fatalf("unexpected %s", cmd)
			case m := <-host.messages:
				t.Fatalf("started despite stop: %T", m.Body)
			default:
			}
		})
	}
}

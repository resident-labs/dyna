package engine

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/providerhost"
)

// slotHost is one provider manager as the engine sees it: a fixed number of
// worker slots, each session's worker (running or parked) and the scratch rule
// for a new HOME. A worker keeps running after its link ends until park.
type slotHost struct {
	mu       sync.Mutex
	free     int
	running  map[contract.SessionID]bool // known workers; false once parked
	noRoom   bool
	scan     chan struct{} // set: a fresh start waits here between its slot checks
	calls    []slotCall
	admitted []contract.SessionID
	drop     map[contract.SessionID]chan struct{}
	messages chan slotMessage
}

type slotCall struct {
	op      string
	session contract.SessionID
	err     error
}

type slotMessage struct {
	session contract.SessionID
	body    contract.BoxMessageBody
}

type slotStream struct {
	fixtureStream
	session contract.SessionID
}

func (h *slotHost) Serve(ctx context.Context, _ private.Activation, id contract.SessionID, _ string, handler http.Handler) error {
	h.mu.Lock()
	full, scan := h.free == 0, h.scan
	if !full && scan != nil {
		h.calls = append(h.calls, slotCall{op: "scan", session: id})
	}
	h.mu.Unlock()
	if !full && scan != nil {
		select {
		case <-scan:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	h.mu.Lock()
	var err error
	switch {
	case full || h.free == 0:
		err = providerhost.ErrCapacity
	case h.noRoom:
		err = providerhost.ErrNoRoom
	default:
		h.free--
		h.running[id] = true
	}
	h.mu.Unlock()
	return h.answer(ctx, "serve", id, err, handler)
}

func (h *slotHost) Resume(ctx context.Context, _ private.Activation, id contract.SessionID, _ string, handler http.Handler) error {
	h.mu.Lock()
	running, known := h.running[id]
	var err error
	switch {
	case !known:
		err = providerhost.ErrConversationLost
	case running:
	case h.free == 0:
		err = providerhost.ErrCapacity
	default:
		h.free--
		h.running[id] = true
	}
	h.mu.Unlock()
	return h.answer(ctx, "resume", id, err, handler)
}

func (h *slotHost) Reattach(ctx context.Context, _ private.Activation, id contract.SessionID, _ string, handler http.Handler) error {
	h.mu.Lock()
	running, known := h.running[id]
	var err error
	switch {
	case !known:
		err = providerhost.ErrConversationLost
	case !running:
		err = providerhost.ErrCapacity
	}
	h.mu.Unlock()
	return h.answer(ctx, "reattach", id, err, handler)
}

func (*slotHost) Retire(context.Context, private.Activation, contract.SessionID, string) error {
	return nil
}

func (h *slotHost) answer(ctx context.Context, op string, id contract.SessionID, err error, handler http.Handler) error {
	h.mu.Lock()
	h.calls = append(h.calls, slotCall{op: op, session: id, err: err})
	if err == nil {
		h.admitted = append(h.admitted, id)
	}
	drop := h.drop[id]
	h.mu.Unlock()
	if err != nil {
		return err
	}
	providerhost.LinkReady(ctx)
	stream := handler.(slotStream)
	for {
		select {
		case m := <-stream.messages:
			select {
			case h.messages <- slotMessage{id, m.Body}:
			case <-ctx.Done():
				return ctx.Err()
			}
		case <-drop:
			stream.lost()
			return providerhost.ErrDisconnected
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// count reports the answered requests of one session that match.
func (h *slotHost) count(op string, id contract.SessionID, err error) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, c := range h.calls {
		if c.op == op && c.session == id && errors.Is(c.err, err) && (err != nil || c.err == nil) {
			n++
		}
	}
	return n
}

func (h *slotHost) callsOf(id contract.SessionID) []slotCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	var calls []slotCall
	for _, c := range h.calls {
		if c.session == id {
			calls = append(calls, c)
		}
	}
	return calls
}

// free changes the slots another room's workers hold.
func (h *slotHost) adjust(slots int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.free += slots
}

type admissionRig struct {
	t          *testing.T
	s          *Service
	ctx        context.Context
	room       contract.RoomID
	owner      contract.Principal
	activation private.Activation
	host       *slotHost
	ids        map[string]contract.SessionID
}

// newAdmissionRig starts compute-only sessions that share one provider
// activation with free worker slots.
func newAdmissionRig(t *testing.T, free int, names ...string) *admissionRig {
	s, room, _, owner := agySetup(t)
	s.now = time.Now
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	r := &admissionRig{t: t, s: s, ctx: ctx, room: room, owner: owner, ids: make(map[string]contract.SessionID),
		host: &slotHost{free: free, running: make(map[contract.SessionID]bool), drop: make(map[contract.SessionID]chan struct{}), messages: make(chan slotMessage)}}
	for _, name := range names {
		r.ids[name] = startOn(t, s, room, name, "other", "host")
		readySession(t, s, r.ids[name])
		r.host.drop[r.ids[name]] = make(chan struct{})
	}
	r.activation = activateTestModel(t, s)
	s.SetRuntime(ctx, ctx, r.host, func(c private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		return slotStream{fixtureStream{messages: m, lost: lost}, c.Session}
	})
	for _, name := range names {
		caller := boxCaller(r.ids[name])
		if _, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}); p != nil {
			t.Fatal(p)
		}
		compute, p := testChannel(t, s, ctx, caller)
		if p != nil {
			t.Fatal(p)
		}
		newComputeBox(t, s, r.ids[name], "compute").serve(ctx, compute)
	}
	return r
}

func (r *admissionRig) post(name, text string) {
	r.t.Helper()
	if _, p := r.s.Post(r.ctx, r.owner, contract.PostRequest{Room: r.room, Text: text, Mentions: []string{name}}); p != nil {
		r.t.Fatal(p)
	}
}

// next is the next turn start any worker receives.
func (r *admissionRig) next() (string, contract.TurnStart) {
	r.t.Helper()
	for {
		select {
		case m := <-r.host.messages:
			if start, ok := m.body.(contract.TurnStart); ok {
				for name, id := range r.ids {
					if id == m.session {
						return name, start
					}
				}
			}
		case <-r.ctx.Done():
			r.t.Fatal(r.ctx.Err())
		}
	}
}

func (r *admissionRig) expect(want string) contract.TurnStart {
	r.t.Helper()
	got, start := r.next()
	if got != want {
		r.t.Fatalf("%s started before %s; admitted %v", got, want, r.host.admitted)
	}
	return start
}

// settle completes the turn and ends its link. With park its worker exits
// and frees its slot; otherwise the worker stays running, as in its grace.
func (r *admissionRig) settle(name string, start contract.TurnStart, park bool) {
	r.t.Helper()
	id := r.ids[name]
	binding := private.Conversation{Session: id, Room: r.room, Generation: start.Conversation.Generation, Workspace: "compute", Model: start.Model, Activation: r.activation}
	if _, p := r.s.RuntimeTurnOutput(r.ctx, binding, contract.TurnOutputRequest{Turn: start.Turn, Model: start.Model.ID, Outcome: contract.TurnCompleted}); p != nil {
		r.t.Fatal(p)
	}
	handle, ok := r.s.lookupSession(id)
	if !ok {
		r.t.Fatal("no session")
	}
	handle.DetachRuntime()
	handle.Unlock()
	if park {
		r.host.mu.Lock()
		r.host.running[id] = false
		r.host.free++
		r.host.mu.Unlock()
	}
}

// parked gives each session a parked worker, as after an earlier turn.
func (r *admissionRig) parked(names ...string) {
	r.t.Helper()
	for _, name := range names {
		r.post(name, "earlier")
		r.settle(name, r.expect(name), true)
	}
}

// A worker parks in the oldest link's retry gap, then a younger session with
// a parked worker arrives. Racing for the slot, the younger link took it at once:
// its first resume landed seconds before the oldest's next backed-off retry.
func TestRuntimeAdmissionOrderAfterAPark(t *testing.T) {
	r := newAdmissionRig(t, 1, "older", "younger")
	r.parked("younger")
	r.host.adjust(-1) // another room's worker holds the only slot
	r.post("older", "waiting")
	waitFor(t, func() bool { return r.host.count("serve", r.ids["older"], providerhost.ErrCapacity) >= 2 })
	r.host.adjust(1)
	r.post("younger", "arrives")
	r.expect("older")
	if r.host.count("resume", r.ids["younger"], nil) != 0 || r.host.count("reattach", r.ids["younger"], providerhost.ErrCapacity) != 1 {
		t.Fatalf("younger link asked for a slot out of turn: %+v", r.host.callsOf(r.ids["younger"]))
	}
	// The younger link is now the oldest and takes the next slot.
	r.host.adjust(1)
	r.expect("younger")
}

// The oldest link's request is still scanning scratch with a slot free when a
// younger parked session arrives. It must not take that slot.
func TestRuntimeAdmissionOrderDuringAScan(t *testing.T) {
	r := newAdmissionRig(t, 1, "older", "younger")
	r.parked("younger")
	scan := make(chan struct{})
	r.host.mu.Lock()
	r.host.scan = scan
	r.host.mu.Unlock()
	r.post("older", "fresh start")
	waitFor(t, func() bool { return r.host.count("scan", r.ids["older"], nil) == 1 })
	r.post("younger", "arrives")
	waitFor(t, func() bool { return r.host.count("reattach", r.ids["younger"], providerhost.ErrCapacity) == 1 })
	close(scan)
	r.expect("older")
	r.host.adjust(1)
	r.expect("younger")
	if r.host.count("resume", r.ids["younger"], providerhost.ErrCapacity)+r.host.count("resume", r.ids["younger"], nil) == 0 {
		t.Fatal("younger never asked for a slot")
	}
}

// A fresh start refused only for scratch room doesn't hold up resumes, which
// need no new HOME: the one waiting behind it starts, and so does a new one.
// A slot refusal holds them up again.
func TestRuntimeAdmissionStorageLetsResumesThrough(t *testing.T) {
	r := newAdmissionRig(t, 1, "older", "waiting", "arriving")
	r.parked("waiting", "arriving")
	r.host.adjust(-1)
	r.post("older", "fresh start")
	waitFor(t, func() bool { return r.host.count("serve", r.ids["older"], providerhost.ErrCapacity) >= 1 })
	r.post("waiting", "resume")
	waitFor(t, func() bool { return r.host.count("reattach", r.ids["waiting"], providerhost.ErrCapacity) == 1 })
	r.host.mu.Lock()
	r.host.noRoom = true
	r.host.free++
	r.host.mu.Unlock()
	r.expect("waiting")
	if r.host.count("serve", r.ids["older"], providerhost.ErrNoRoom) == 0 {
		t.Fatal("resume started without a storage refusal of the oldest")
	}
	r.host.adjust(1)
	r.post("arriving", "resume")
	r.expect("arriving")
	if r.host.count("reattach", r.ids["arriving"], nil) != 0 {
		t.Fatal("arrival was held behind a storage refusal")
	}
}

// The disk recovers after a storage refusal, and the oldest link's next
// request is scanning with the slot free when a parked session arrives. The
// earlier refusal no longer lets that resume take the slot.
func TestRuntimeAdmissionStorageRecoveryDuringAScan(t *testing.T) {
	r := newAdmissionRig(t, 1, "older", "arriving")
	r.parked("arriving")
	r.host.mu.Lock()
	r.host.noRoom = true
	r.host.mu.Unlock()
	r.post("older", "fresh start")
	waitFor(t, func() bool { return r.host.count("serve", r.ids["older"], providerhost.ErrNoRoom) >= 1 })
	scan := make(chan struct{})
	r.host.mu.Lock()
	r.host.noRoom, r.host.scan = false, scan
	r.host.mu.Unlock()
	waitFor(t, func() bool { return r.host.count("scan", r.ids["older"], nil) == 1 })
	r.post("arriving", "resume")
	waitFor(t, func() bool { return r.host.count("reattach", r.ids["arriving"], providerhost.ErrCapacity) == 1 })
	close(scan)
	r.expect("older")
	if r.host.count("resume", r.ids["arriving"], nil) != 0 {
		t.Fatal("a stale storage refusal let a resume take the slot")
	}
}

// Stopping the oldest link ends its turn unstarted, without another host call,
// and the next link asks at once. A fresh start behind it never called the host.
func TestRuntimeAdmissionStopHandsOn(t *testing.T) {
	r := newAdmissionRig(t, 0, "older", "younger")
	r.post("older", "waiting")
	waitFor(t, func() bool { return r.host.count("serve", r.ids["older"], providerhost.ErrCapacity) >= 1 })
	r.post("younger", "fresh behind")
	waitFor(t, func() bool { return r.host.count("serve", r.ids["older"], providerhost.ErrCapacity) >= 3 })
	if calls := r.host.callsOf(r.ids["younger"]); len(calls) != 0 {
		t.Fatalf("a fresh start behind the line called the host: %+v", calls)
	}
	if res, p := r.s.SessionStop(r.ctx, r.owner, contract.SessionStopRequest{Session: r.ids["older"]}); p != nil || !res.Stopping {
		t.Fatalf("stop: %+v %v", res, p)
	}
	waitFor(t, func() bool { return r.host.count("serve", r.ids["younger"], providerhost.ErrCapacity) == 1 })
	waitFor(t, func() bool { v, err := r.s.store.Session(r.ctx, r.ids["older"]); return err == nil && v.Turn == "" })
	stopped := len(r.host.callsOf(r.ids["older"]))
	r.host.adjust(1)
	r.expect("younger")
	if len(r.host.callsOf(r.ids["older"])) != stopped {
		t.Fatal("a stopped link asked the host again")
	}
	events, err := r.s.store.Events(r.ctx, r.room, 0, 200, []contract.EventType{contract.TurnEnded{}.EventType()})
	if err != nil {
		t.Fatal(err)
	}
	ended := slices.IndexFunc(events, func(e contract.Event) bool {
		end := e.Body.(contract.TurnEnded)
		return end.Session == r.ids["older"] && end.Outcome == contract.TurnStopped && end.Cause == contract.CauseNotStarted
	})
	if ended < 0 {
		t.Fatal("stopped turn did not end unstarted")
	}
}

// A worker still running reattaches while others wait, and so does an
// admitted turn that lost its link: neither needs a slot or waits its turn.
func TestRuntimeAdmissionLiveWorkersSkipTheLine(t *testing.T) {
	r := newAdmissionRig(t, 2, "older", "warm", "busy")
	r.post("warm", "earlier")
	r.settle("warm", r.expect("warm"), false)
	r.post("busy", "long turn")
	busy := r.expect("busy")
	r.post("older", "waiting")
	waitFor(t, func() bool { return r.host.count("serve", r.ids["older"], providerhost.ErrCapacity) >= 1 })
	r.post("warm", "next")
	r.expect("warm")
	if r.host.count("reattach", r.ids["warm"], nil) != 1 {
		t.Fatalf("warm worker: %+v", r.host.callsOf(r.ids["warm"]))
	}
	r.host.drop[r.ids["busy"]] <- struct{}{}
	if got := r.expect("busy"); got.Turn != busy.Turn {
		t.Fatalf("reconnect replayed %s, want %s", got.Turn, busy.Turn)
	}
	if r.host.count("resume", r.ids["busy"], nil) != 1 || len(r.host.admitted) != 4 {
		t.Fatalf("admitted reconnect: %+v; admitted %v", r.host.callsOf(r.ids["busy"]), r.host.admitted)
	}
}

// agentSlotHost has one worker slot. It records the generation of every
// request, so each workflow agent's requests are told apart.
type agentSlotHost struct {
	fixtureRuntime
	mu    sync.Mutex
	free  int
	asked []string
}

func (h *agentSlotHost) Serve(ctx context.Context, a private.Activation, id contract.SessionID, g string, handler http.Handler) error {
	h.mu.Lock()
	h.asked = append(h.asked, g)
	full := h.free == 0
	if !full {
		h.free--
	}
	h.mu.Unlock()
	if full {
		return providerhost.ErrCapacity
	}
	return h.fixtureRuntime.Serve(ctx, a, id, g, handler)
}

// A session arriving behind two workflow agents gets the second slot. Only
// the first agent calls the host while all three wait.
func TestRuntimeAdmissionOrdersWorkflowAgents(t *testing.T) {
	r, run := capacityRig(t, "")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	host := &agentSlotHost{fixtureRuntime: fixtureRuntime{messages: make(chan contract.BoxMessage)}}
	r.s.SetRuntime(ctx, ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
		return fixtureStream{messages: m, lost: lost}
	})
	asked := func() []string {
		host.mu.Lock()
		defer host.mu.Unlock()
		return slices.Clone(host.asked)
	}
	for i, key := range []string{"older", "younger"} {
		node := r.nodeStart(run, key, contract.Workflow2Agent, func(req *contract.Workflow2NodeStartRequest) {
			req.Profile, req.Name = "other", key
			req.Grant = &contract.Workflow2AgentGrant{Cwd: "/tmp/test", ReadOnly: true}
		})
		turn := contract.AgentTurn{ID: node.Agent, Run: run, Node: key, Name: key, Persist: true, Prompt: key, Post: true, Tools: contract.AgentReadOnlyTools, Dir: "/tmp/test", Profile: contract.WorkflowProfile{Name: "other"}}
		go r.s.AgentDispatch(ctx, r.owner, contract.AgentDispatchRequest{Workspace: "compute", Turn: turn})
		waitFor(t, func() bool {
			r.s.admissions.mu.Lock()
			defer r.s.admissions.mu.Unlock()
			for _, line := range r.s.admissions.lines {
				if len(line.tickets) == i+1 {
					return true
				}
			}
			return false
		})
	}
	sid := startOn(t, r.s, r.room, "interactive", "other", "host")
	readySession(t, r.s, sid)
	caller := boxCaller(sid)
	if _, p := r.s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}); p != nil {
		t.Fatal(p)
	}
	compute, p := testChannel(t, r.s, ctx, caller)
	if p != nil {
		t.Fatal(p)
	}
	newComputeBox(t, r.s, sid, "compute").serve(ctx, compute)
	wakeSession(t, r.s, ctx, r.room, sid)
	waitFor(t, func() bool {
		activity, _, _ := r.s.live.Activity(sid)
		return activity.Kind == contract.ActivityModelWait && len(asked()) >= 2
	})
	if calls := asked(); slices.ContainsFunc(calls, func(g string) bool { return g != calls[0] }) {
		t.Fatalf("a later agent asked for a slot out of turn: %v", calls)
	}
	for _, want := range []string{"older", "interactive", "younger"} {
		host.mu.Lock()
		host.free++
		host.mu.Unlock()
		select {
		case m := <-host.messages:
			var got string
			switch turn := m.Body.(type) {
			case contract.AgentTurn:
				got = turn.Node
			case contract.TurnStart:
				got = "interactive"
			}
			if got != want {
				t.Fatalf("%s started before %s", got, want)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

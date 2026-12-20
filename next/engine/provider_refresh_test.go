package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/live"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
)

type refreshRuntimes struct {
	*fakeRuntimes
	published         []private.Activation
	missingReceipt    bool
	check             func([]private.RefreshWorker) ([]private.RefreshWorker, error)
	restored          []private.RefreshWorker
	aborted, finished []private.Activation
	refuseStart       bool
}

func (*fakeRuntimes) CheckRefresh(_ context.Context, _ private.Activation, workers []private.RefreshWorker) ([]private.RefreshWorker, error) {
	return workers, nil
}
func (f *fakeRuntimes) StopForRefresh(ctx context.Context, a private.Activation, _ []private.RefreshWorker) error {
	return f.StopPublished(ctx, a)
}
func (f *fakeRuntimes) StartRefresh(ctx context.Context, _, a private.Activation, _ []private.RefreshWorker) error {
	return f.Start(ctx, a)
}
func (f *fakeRuntimes) AbortRefresh(ctx context.Context, _, a private.Activation) error {
	return f.Stop(ctx, a)
}
func (*fakeRuntimes) FinishRefresh(context.Context, private.Activation) error { return nil }

func (f *refreshRuntimes) CheckRefresh(_ context.Context, _ private.Activation, workers []private.RefreshWorker) ([]private.RefreshWorker, error) {
	if f.check != nil {
		return f.check(workers)
	}
	return workers, nil
}
func (f *refreshRuntimes) StopForRefresh(ctx context.Context, a private.Activation, _ []private.RefreshWorker) error {
	return f.StopPublished(ctx, a)
}
func (f *refreshRuntimes) StartRefresh(ctx context.Context, _, a private.Activation, workers []private.RefreshWorker) error {
	if f.refuseStart {
		return providerhost.ErrRefreshUnsafe
	}
	f.restored = slices.Clone(workers)
	return f.Start(ctx, a)
}
func (f *refreshRuntimes) AbortRefresh(ctx context.Context, _, a private.Activation) error {
	f.aborted = append(f.aborted, a)
	return f.Stop(ctx, a)
}
func (f *refreshRuntimes) FinishRefresh(_ context.Context, a private.Activation) error {
	f.finished = append(f.finished, a)
	return nil
}

func (f *refreshRuntimes) StopPublished(ctx context.Context, a private.Activation) error {
	f.published = append(f.published, a)
	if f.missingReceipt {
		return providerhost.ErrRuntimeLost
	}
	return f.Stop(ctx, a)
}

func refreshRig(t *testing.T) (*gateRig, *refreshRuntimes, contract.AccountsRefreshRequest) {
	t.Helper()
	r := newGateRig(t, gateProfiles)
	r.actions.service.runtime.ctx = t.Context()
	f := &refreshRuntimes{fakeRuntimes: r.runtimes}
	r.actions.SetProviderRuntimes(f, contract.HarnessPig)
	if _, p := r.activate("a"); p != nil {
		t.Fatal(p)
	}
	f.calls = nil
	return r, f, contract.AccountsRefreshRequest{Account: "a", Generation: f.names[contract.ProviderAnthropic].Generation, Confirm: true}
}

func TestRefreshIdleRuntime(t *testing.T) {
	r, f, req := refreshRig(t)
	old := f.names[contract.ProviderAnthropic]
	a := r.actions
	if err := r.st.NoteBoxHello(r.ctx, "b1", contract.BoxHelloRequest{ComputeOnly: true, Workspace: "workspace", Conversations: true}, ""); err != nil {
		t.Fatal(err)
	}
	dispatch := func(turn contract.TurnID) store.SessionDispatch {
		t.Helper()
		start, err := a.service.engineEvent("r", contract.TurnStarted{})
		if err != nil {
			t.Fatal(err)
		}
		start.Time = start.Time.Add(time.Second)
		d, err := a.service.dispatchConversation(contract.WithComputeCoreReady(r.ctx, true), "s1", turn, start, false, false, "")
		if err != nil || d.Turn != turn {
			t.Fatalf("dispatch: %+v %v", d, err)
		}
		return d
	}
	r.postForDispatch("initial")
	first := dispatch("first")
	// This turn is accepted by the engine, but no worker has claimed it yet.
	if _, p := a.AccountsRefresh(r.ctx, owner, req); p == nil || p.Code != contract.ErrConflict || len(f.calls) != 0 {
		t.Fatalf("interrupted accepted turn: %v %v", p, f.calls)
	}
	binding := private.Conversation{Session: "s1", Room: "r", Workspace: first.Conversation.Workspace, Generation: first.Conversation.Generation, Activation: old, Model: first.Conversation.Model}
	if claim, err := r.st.ClaimWorker(r.ctx, binding, first.Turn); err != nil || !claim.Fresh {
		t.Fatal(claim, err)
	}
	if err := r.st.RuntimeDeliveryDone(r.ctx, binding, first.Turn, first.Inputs[0].Seq); err != nil {
		t.Fatal(err)
	}
	ended, err := a.service.engineEvent("r", contract.TurnEnded{Session: "s1", Turn: "first", Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.st.EndTurn(r.ctx, "s1", contract.TurnOutputRequest{Turn: "first", Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed, ModelRetryAfterSeconds: 86400}, ended); err != nil {
		t.Fatal(err)
	}
	deadline := rows(t, r.st, "SELECT due FROM model_retry_inputs WHERE session='s1'")
	if out, p := a.AccountsRefresh(r.ctx, owner, contract.AccountsRefreshRequest{Account: "a"}); p != nil || out.Generation != old.Generation || out.Account != "a" || len(f.calls) != 0 || len(f.revoked) != 0 {
		t.Fatalf("preview: %+v %v %v", out, p, f.calls)
	}
	r.heldThroughout(old)
	probe := f.probe
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	f.probe = func(call string) {
		cancel() // The owner can disconnect once the route has closed.
		probe(call)
		if got := r.admit("s1"); got.Hold != contract.ProviderHoldSwitching {
			t.Errorf("%s admitted new work: %+v", call, got)
		}
	}
	out, p := a.AccountsRefresh(ctx, owner, req)
	next := f.names[old.Provider]
	if p != nil || out.Account != "a" || out.Generation <= old.Generation || next.Generation != out.Generation || !slices.Equal(f.published, []private.Activation{old}) || !slices.Equal(f.calls, []string{"stop a", "start a"}) {
		t.Fatalf("refresh: %+v %v %+v %v %v", out, p, next, f.published, f.calls)
	}
	if got := rows(t, r.st, "SELECT model_retry_at FROM sessions WHERE id='s1'"); got != deadline || got != rows(t, r.st, "SELECT due FROM model_retry_inputs WHERE session='s1'") {
		t.Fatalf("same account advanced retry from %d to %d", deadline, got)
	}
	if _, p := a.AccountsRefresh(r.ctx, owner, req); p == nil || len(f.calls) != 2 {
		t.Fatalf("reused confirmation: %v %v", p, f.calls)
	}
	r.postForDispatch("owner")
	continued := dispatch("continued")
	if continued.Conversation.Generation != first.Conversation.Generation || continued.Conversation.Activation != next || continued.Conversation.Recovery != "" || len(f.restored) != 1 || f.restored[0].Generation != binding.Generation {
		t.Fatalf("expected original conversation on replacement: %+v, restored %+v", continued, f.restored)
	}
	if _, err := r.st.ClaimWorker(r.ctx, binding, continued.Turn); !errors.Is(err, store.ErrConversationHeld) {
		t.Fatalf("old worker: %v", err)
	}
	stale := &live.RuntimeLink{Activation: old.Generation, Generation: binding.Generation, Workspace: binding.Workspace, Err: providerhost.ErrRuntimeLost}
	if err := a.service.recoverLink(r.ctx, r.sessions["s1"], stale, &runtimeLinkRetry{}); err != nil {
		t.Fatal(err)
	}
	binding.Activation = next
	if claim, err := r.st.ClaimWorker(r.ctx, binding, continued.Turn); err != nil || claim.Fresh || claim.Pending != continued.Turn {
		t.Fatalf("did not strictly resume: %+v %v", claim, err)
	}
	if rows(t, r.st, `SELECT count(*) FROM conversation_receipts WHERE generation='first' AND confirmed_turn='first'`) != 1 {
		t.Fatal("lost native delivery receipt")
	}
}

func TestRefreshRefusesBeforeChangingAnything(t *testing.T) {
	for _, scenario := range []string{"session", "incomplete", "wrong account", "wrong generation", "unactivated", "held", "lost live marker", "mismatched live", "generation lost", "busy switch", "busy account", "unknown turn", "local PiG", "running agent", "handoff", "request", "shutdown", "dispatch drained", "sign-out", "rebound", "google"} {
		t.Run(scenario, func(t *testing.T) {
			r, f, req := refreshRig(t)
			caller := owner
			switch scenario {
			case "session":
				caller = contract.Principal{Kind: contract.PrincipalSession, Session: "s1"}
			case "incomplete":
				req.Generation = 0
			case "wrong account":
				req.Account = "b"
			case "wrong generation":
				req.Generation++
			case "unactivated":
				req.Account = "z"
			case "held":
				sqlExec(t, r.st, `UPDATE provider_activations SET state='held'`)
			case "lost live marker":
				sqlExec(t, r.st, `UPDATE provider_activations SET live_account='',live_generation=0`)
			case "mismatched live":
				sqlExec(t, r.st, `UPDATE provider_activations SET live_generation=99`)
			case "generation lost":
				sqlExec(t, r.st, `UPDATE provider_activation_seq SET generation=0`)
			case "busy switch":
				r.actions.switchMu.Lock()
				defer r.actions.switchMu.Unlock()
			case "busy account":
				r.actions.removeMu.Lock()
				defer r.actions.removeMu.Unlock()
			case "local PiG":
				local, err := json.Marshal(store.ConversationBinding{Harness: contract.HarnessPig, Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "claude"}})
				if err != nil {
					t.Fatal(err)
				}
				sqlExec(t, r.st, `INSERT INTO session_conversations(session,turn,generation,binding,recovery,workspace) VALUES('s3','turn','gen',?,'','w')`, local)
				fallthrough
			case "unknown turn":
				sqlExec(t, r.st, `INSERT INTO turns(id,session,started_at,outcome,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens) VALUES('turn','s3',0,'','',0,0,0,0)`)
			case "running agent":
				sqlExec(t, r.st, `INSERT INTO agents(id,session,turn,name,state,started_at) VALUES('agent','s3','','worker','running',1)`)
			case "handoff":
				sqlExec(t, r.st, `INSERT INTO session_handoffs(session,generation,request,target,expires) VALUES('s1','outgoing','request','',?)`, time.Now().Add(time.Minute).UnixMilli())
			case "request":
				flight, done, err := r.actions.countIDs(r.ctx, []string{"pa"})
				if err != nil {
					t.Fatal(err)
				}
				defer done()
				defer func() {
					if flight.Err() != nil {
						t.Error("refresh canceled a request")
					}
				}()
			case "shutdown":
				ctx, cancel := context.WithCancel(r.ctx)
				r.actions.service.runtime.ctx = ctx
				cancel()
			case "dispatch drained":
				r.st.DrainDispatch()
			case "sign-out":
				r.actions.credentials = func(context.Context) ([]model.Credential, error) { return nil, nil }
			case "google":
				sqlExec(t, r.st, `UPDATE accounts SET provider='antigravity' WHERE id='a'; UPDATE provider_activations SET provider='antigravity'`)
			case "rebound":
				list := r.actions.credentials
				r.actions.credentials = func(ctx context.Context) ([]model.Credential, error) {
					sqlExec(t, r.st, "UPDATE accounts SET proxy_id='other' WHERE id='a'")
					return list(ctx)
				}
			}
			before, err := r.st.ProviderActivations(r.ctx)
			if err != nil {
				t.Fatal(err)
			}
			_, p := r.actions.AccountsRefresh(r.ctx, caller, req)
			after, err := r.st.ProviderActivations(r.ctx)
			if p == nil || err != nil || after.Revision != before.Revision || len(f.calls) != 0 || len(f.revoked) != 0 || len(f.published) != 0 {
				t.Fatalf("refresh was not refused cleanly: %v %v %+v %v %v", p, err, after, f.calls, f.revoked)
			}
		})
	}
}

func TestRefreshHoldsWithoutProofOrStart(t *testing.T) {
	for _, failure := range []string{"missing receipt", "unsafe start"} {
		t.Run(failure, func(t *testing.T) {
			r, f, req := refreshRig(t)
			old := f.names[contract.ProviderAnthropic]
			f.missingReceipt = failure == "missing receipt"
			f.refuseStart = !f.missingReceipt
			if _, p := r.actions.AccountsRefresh(r.ctx, owner, req); p == nil {
				t.Fatal("reported success")
			}
			snap, err := r.st.ProviderActivations(r.ctx)
			row := snap.Providers[old.Provider]
			if err != nil || row.State != contract.ProviderHeld || row.Activation != old || len(f.published) != 1 || f.missingReceipt && (row.Live != old || len(f.calls) != 0) || f.refuseStart && row.Live.Account != "" {
				t.Fatalf("unsafe hold: %+v %v %v", row, err, f.calls)
			}
			calls := len(f.calls)
			if _, p := r.actions.AccountsRefresh(r.ctx, owner, req); p == nil || len(f.calls) != calls || len(f.published) != 1 {
				t.Fatal("refresh attempted recovery")
			}
		})
	}
}

func TestRefreshLeavesOtherProvidersWorking(t *testing.T) {
	r, _, req := refreshRig(t)
	if _, p := r.activate("z"); p != nil {
		t.Fatal(p)
	}
	if err := r.st.NoteBoxHello(r.ctx, "b3", contract.BoxHelloRequest{ComputeOnly: true, Workspace: "workspace", Conversations: true}, ""); err != nil {
		t.Fatal(err)
	}
	other := r.runtimes.names[contract.ProviderZAI]
	sqlExec(t, r.st, `INSERT INTO agents(id,session,turn,name,state,started_at) VALUES('agent','s3','','worker','running',1)`)
	raw, err := json.Marshal(store.ConversationBinding{Harness: contract.HarnessPig, Activation: other})
	if err != nil {
		t.Fatal(err)
	}
	sqlExec(t, r.st, `INSERT INTO agent_conversations(session,name,agent,generation,binding,workspace,provider) VALUES('s3','worker','agent','gen',?,'workspace',?)`, raw, other.Provider)
	flight, done, err := r.actions.countIDs(r.ctx, []string{"pz"})
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if _, p := r.actions.AccountsRefresh(r.ctx, owner, req); p != nil || flight.Err() != nil || r.runtimes.names[other.Provider] != other {
		t.Fatalf("other work: %v %v %v", p, flight.Err(), r.runtimes.names)
	}
}

func TestRefreshProtectsIncomingHandoff(t *testing.T) {
	r, f, req := refreshRig(t)
	if _, p := r.activate("z"); p != nil {
		t.Fatal(p)
	}
	f.calls = nil
	binding := func(provider contract.AccountProvider) []byte {
		raw, err := json.Marshal(store.ConversationBinding{Harness: contract.HarnessPig, Activation: f.names[provider]})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	sqlExec(t, r.st, `INSERT INTO session_conversations(session,turn,generation,binding,recovery,workspace) VALUES('s3','t','gen',?,'','w')`, binding(contract.ProviderZAI))
	sqlExec(t, r.st, `INSERT INTO session_handoffs(session,generation,request,target,expires) VALUES('s3','gen','req',?,?)`, binding(contract.ProviderAnthropic), time.Now().Add(time.Minute).UnixMilli())
	for _, state := range []string{"requested", "answered"} {
		if state == "answered" {
			if err := r.st.FinishHandoff(r.ctx, "s3", contract.HandoffResultRequest{Generation: "gen", Request: "req", Summary: "progress"}, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if _, p := r.actions.AccountsRefresh(r.ctx, owner, req); p == nil || p.Code != contract.ErrConflict || len(f.calls) != 0 {
			t.Fatalf("invalidated %s handoff: %v %v", state, p, f.calls)
		}
	}
}

func TestRefreshVibeRequiresIdlePublishedSignIn(t *testing.T) {
	for _, scenario := range []string{"idle", "inactive", "stale", "busy", "missing sign-in", "missing receipt", "disabled"} {
		t.Run(scenario, func(t *testing.T) {
			r, id, other := newVibeGateRig(t)
			a := r.actions
			a.service.runtime.ctx = t.Context()
			f := &refreshRuntimes{fakeRuntimes: r.runtimes}
			a.SetProviderRuntimes(f, contract.HarnessVibe)
			if _, p := r.activate(id); p != nil {
				t.Fatal(p)
			}
			a.credentials = func(context.Context) ([]model.Credential, error) { t.Fatal("looked up Vibe in proxy"); return nil, nil }
			f.calls = nil
			old := f.names[contract.ProviderVibe]
			req := contract.AccountsRefreshRequest{Account: id}
			if out, p := a.AccountsRefresh(r.ctx, owner, req); p != nil || out.Generation != old.Generation || out.Account != id || len(f.calls) != 0 {
				t.Fatalf("preview: %+v %v", out, p)
			}
			req.Generation, req.Confirm = old.Generation, true
			switch scenario {
			case "inactive":
				req.Account = other
			case "stale":
				req.Generation++
			case "busy":
				sqlExec(t, r.st, `INSERT INTO turns(id,session,started_at,outcome,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens) VALUES('turn','s3',0,'','',0,0,0,0)`)
			case "missing sign-in":
				if err := os.Remove(a.service.layout.HostVibeToken(string(id)) + "/.env"); err != nil {
					t.Fatal(err)
				}
			case "missing receipt":
				f.missingReceipt = true
			case "disabled":
				a.SetProviderRuntimes(f, contract.HarnessPig)
			}
			out, p := a.AccountsRefresh(r.ctx, owner, req)
			snap, err := r.st.ProviderActivations(r.ctx)
			if err != nil {
				t.Fatal(err)
			}
			row := snap.Providers[contract.ProviderVibe]
			switch scenario {
			case "idle":
				if p != nil || out.Account != id || out.Generation <= old.Generation || !row.Serving() || row.Live != f.names[contract.ProviderVibe] || row.Account != id || !slices.Equal(f.published, []private.Activation{old}) || len(f.calls) != 2 {
					t.Fatalf("refresh: %+v %v %+v %v", out, p, row, f.calls)
				}
			case "missing receipt":
				if p == nil || row.State != contract.ProviderHeld || len(f.calls) != 0 {
					t.Fatalf("missing proof: %+v %v", row, p)
				}
			default:
				if p == nil || !row.Serving() || row.Live != old || len(f.published) != 0 || len(f.calls) != 0 {
					t.Fatalf("unsafe refresh: %+v %v", row, p)
				}
			}
		})
	}
}

func TestVibeRefreshAlongsideLocalPiG(t *testing.T) {
	r, id, _ := newVibeGateRig(t)
	r.actions.legacyFixture = true
	a := r.actions
	a.service.runtime.ctx = t.Context()
	f := &refreshRuntimes{fakeRuntimes: r.runtimes}
	a.SetProviderRuntimes(f, contract.HarnessVibe, contract.HarnessPig)
	if _, p := r.activate(id); p != nil {
		t.Fatal(p)
	}
	f.calls = nil
	r.postForDispatch("initial")
	start, err := a.service.engineEvent("r", contract.TurnStarted{})
	if err != nil {
		t.Fatal(err)
	}
	d, err := a.service.dispatchConversation(contract.WithComputeCoreReady(r.ctx, true), "s1", "local", start, false, false, "")
	if err != nil || d.Turn != "local" || d.Conversation.Harness != contract.HarnessPig || d.Conversation.Activation != (private.Activation{}) {
		t.Fatalf("local dispatch %+v: %v", d, err)
	}
	preview := contract.AccountsRefreshRequest{Account: id}
	out, p := a.AccountsRefresh(r.ctx, owner, preview)
	if p != nil || out.Generation <= 0 || len(f.calls) != 0 {
		t.Fatalf("preview %+v: %v", out, p)
	}
	confirm := contract.AccountsRefreshRequest{Account: id, Generation: out.Generation, Confirm: true}
	raw, err := json.Marshal(d.Conversation.ConversationBinding)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{`, `null`, `{}`, `{"Harness":"pig","Model":{"provider":"anthropic","id":"claude"}}`, `{"Harness":"pig","Model":{"provider":"anthropic","id":"claude"},"Activation":{}}`, strings.Replace(string(raw), `"pig"`, `"vibe"`, 1), strings.Replace(string(raw), `"Generation":0`, `"Generation":1`, 1)} {
		sqlExec(t, r.st, `UPDATE session_conversations SET binding=? WHERE session='s1'`, []byte(bad))
		if _, p := a.AccountsRefresh(r.ctx, owner, confirm); p == nil || p.Code != contract.ErrConflict || len(f.calls) != 0 {
			t.Fatalf("accepted %q: %v", bad, p)
		}
	}
	sqlExec(t, r.st, `UPDATE session_conversations SET binding=? WHERE session='s1'`, raw)
	if next, p := a.AccountsRefresh(r.ctx, owner, confirm); p != nil || next.Generation <= out.Generation || len(f.calls) != 2 {
		t.Fatalf("refresh %+v: %v", next, p)
	}
	if n := rows(t, r.st, `SELECT count(*) FROM turns WHERE id='local' AND ended_at IS NULL`); n != 1 {
		t.Fatal("local turn interrupted")
	}
}

// The named agent's last node may have been collected. The binding and the
// claim, rather than the workflow's history, establish its current identity.
func seedRefreshWorkers(t *testing.T, r *gateRig, source private.Activation) {
	t.Helper()
	b := store.ConversationBinding{Harness: contract.HarnessPig, Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "claude-opus"}, Activation: source}
	if source.Provider == contract.ProviderAgy {
		b.Harness = contract.HarnessAgy
		b.Model = contract.ModelChoice{Provider: contract.ModelProviderGoogle, ID: "gemini-3.8-flash"}
	} else if source.Provider == contract.ProviderVibe {
		b.Harness = contract.HarnessVibe
		b.Model = contract.ModelChoice{Provider: contract.ModelProviderMistral, ID: "devstral"}
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	sqlExec(t, r.st, `INSERT INTO session_conversations(session,turn,generation,binding,recovery,workspace) VALUES('s1','last','session-gen',?,'','ws')`, raw)
	b.AgentProfile = "test"
	b.ToolPolicy = "workflow-read"
	raw, err = json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	sqlExec(t, r.st, `INSERT INTO agent_conversations(session,name,agent,generation,binding,workspace,provider) VALUES('s1','wf-key','last-agent','agent-gen',?,'ws',?)`, raw, source.Provider)
	sqlExec(t, r.st, `INSERT INTO runtime_workers(session,agent,generation,provider,account,activation) VALUES ('s1','','session-gen',?1,?2,?3),('s1','wf-key','agent-gen',?1,?2,?3),('s1','once-ignored','old',?1,?2,?3),('s1','','retired',?1,?2,?3)`, source.Provider, source.Account, source.Generation)
	sqlExec(t, r.st, `INSERT INTO runtime_checkpoints(session,agent,generation,profile,target,summary) VALUES('s2','','pending','opus',?,'checkpoint')`, source.Generation)
}

func TestRefreshKeepsSessionAndNamedAgent(t *testing.T) {
	for _, harness := range []contract.Harness{contract.HarnessPig, contract.HarnessVibe, contract.HarnessAgy} {
		t.Run(string(harness), func(t *testing.T) {
			var r *gateRig
			var f *refreshRuntimes
			var req contract.AccountsRefreshRequest
			provider := contract.ProviderAnthropic
			if harness == contract.HarnessAgy {
				provider = contract.ProviderAgy
				r, f, req = agyRefreshRig(t)
			} else if harness == contract.HarnessVibe {
				var account contract.AccountID
				r, account, _ = newVibeGateRig(t)
				f = &refreshRuntimes{fakeRuntimes: r.runtimes}
				r.actions.service.runtime.ctx = t.Context()
				r.actions.SetProviderRuntimes(f, harness)
				if _, p := r.activate(account); p != nil {
					t.Fatal(p)
				}
				provider = contract.ProviderVibe
				req = contract.AccountsRefreshRequest{Account: account, Generation: f.names[provider].Generation, Confirm: true}
			} else {
				r, f, req = refreshRig(t)
			}
			seedRefreshWorkers(t, r, f.names[provider])
			for range 2 {
				out, problem := r.actions.AccountsRefresh(r.ctx, owner, req)
				if problem != nil || out.Unavailable != 0 || len(f.restored) != 2 || f.restored[0].Generation != "session-gen" || f.restored[1].Agent != "wf-key" {
					t.Fatal(problem, out, f.restored)
				}
				next := f.names[provider]
				s, err := r.st.SessionConversation(r.ctx, "s1")
				if err != nil || s.Generation != "session-gen" || s.Activation != next || s.Workspace != "ws" || s.Harness != harness {
					t.Fatal(err, s)
				}
				a, err := r.st.AgentConversation(r.ctx, "s1", "wf-key")
				if err != nil || a.Generation != "agent-gen" || a.Activation != next || a.Harness != harness || a.ToolPolicy != "workflow-read" || a.AgentProfile != "test" {
					t.Fatal(err, a)
				}
				if rows(t, r.st, `SELECT count(*) FROM runtime_workers WHERE activation=?`, out.Generation) != 2 || rows(t, r.st, `SELECT target FROM runtime_checkpoints WHERE session='s2'`) != int(out.Generation) || rows(t, r.st, `SELECT count(*) FROM provider_refreshes`) != 0 {
					t.Fatal("refresh did not move only the active claims and pending checkpoint")
				}
				req.Generation = out.Generation
			}
		})
	}
}

func TestRefreshRequiresExactAcknowledgedFileBeforeStop(t *testing.T) {
	for _, path := range []string{"conversations/session-gen/bound.jsonl", "agents/wf-key/agent-gen/bound.jsonl"} {
		t.Run(path, func(t *testing.T) {
			r, f, req := refreshRig(t)
			old := f.names[contract.ProviderAnthropic]
			seedRefreshWorkers(t, r, old)
			sqlExec(t, r.st, `INSERT INTO transcript_offsets(session,path,acked) VALUES
			('s1',?,8),('s1','conversations/session-gen/newer.jsonl',999),
			('s1','agents/wf-key/agent-gen/newer.jsonl',999),('s1','agents/wf-other/agent-gen/bound.jsonl',999),
			('s1','conversations/earlier/bound.jsonl',999)`, path)
			size := int64(7)
			f.check = func(workers []private.RefreshWorker) ([]private.RefreshWorker, error) {
				present := slices.Clone(workers)
				for i := range present {
					present[i].Native = contract.TranscriptFile{Path: "bound.jsonl", Bytes: size}
				}
				return present, nil
			}
			preview := contract.AccountsRefreshRequest{Account: req.Account}
			for _, input := range []contract.AccountsRefreshRequest{preview, req} {
				if _, p := r.actions.AccountsRefresh(r.ctx, owner, input); p == nil || p.Code != contract.ErrConflict || p.Message != store.ErrRefreshTruncated.Error() || len(f.calls) != 0 || r.admit("s1").Activation != old {
					t.Fatal("accepted short native file", p, f.calls)
				}
			}
			size = 9 // one byte not yet mirrored, safe to sync after resume
			for _, input := range []contract.AccountsRefreshRequest{preview, req} {
				if _, p := r.actions.AccountsRefresh(r.ctx, owner, input); p != nil {
					t.Fatal(p)
				}
			}
			if len(f.restored) != 2 {
				t.Fatal(f.restored)
			}
			for _, w := range f.restored {
				if w.Native.Path != "bound.jsonl" || w.Native.Bytes != size {
					t.Fatal("lost native file pin", w)
				}
			}
		})
	}
}

func TestRefreshRechecksBeforeClosingAdmission(t *testing.T) {
	for _, scenario := range []string{"ambiguous", "same worker new turn", "changed agent"} {
		t.Run(scenario, func(t *testing.T) {
			r, f, req := refreshRig(t)
			old := f.names[contract.ProviderAnthropic]
			seedRefreshWorkers(t, r, old)
			f.check = func(workers []private.RefreshWorker) ([]private.RefreshWorker, error) {
				switch scenario {
				case "ambiguous":
					return nil, providerhost.ErrRefreshUnsafe
				case "same worker new turn":
					sqlExec(t, r.st, `UPDATE session_conversations SET turn='later'`)
				case "changed agent":
					sqlExec(t, r.st, `DELETE FROM agent_conversations`)
				}
				return workers, nil
			}
			_, problem := r.actions.AccountsRefresh(r.ctx, owner, req)
			if problem == nil || problem.Code != contract.ErrConflict || len(f.calls) != 0 || r.admit("s1").Activation != old || rows(t, r.st, `SELECT count(*) FROM provider_refreshes`) != 0 {
				t.Fatal(problem, f.calls)
			}
		})
	}
}

func TestRefreshReportsAlreadyMissingAndHonorsClear(t *testing.T) {
	r, f, req := refreshRig(t)
	old := f.names[contract.ProviderAnthropic]
	seedRefreshWorkers(t, r, old)
	f.check = func(workers []private.RefreshWorker) ([]private.RefreshWorker, error) { return workers[:1], nil }
	preview, problem := r.actions.AccountsRefresh(r.ctx, owner, contract.AccountsRefreshRequest{Account: req.Account})
	if problem != nil || preview.Unavailable != 1 || len(f.calls) != 0 {
		t.Fatal(problem, preview)
	}
	f.probe = func(call string) {
		if call != "start a" {
			return
		}
		err := r.st.ClearSession(r.ctx, "s1", contract.Event{ID: "clear", Room: "r", Time: time.Now(), From: owner, Body: contract.SessionCleared{Session: "s1"}})
		if err != nil {
			t.Fatal(err)
		}
		if workers, err := r.st.RetiringWorkers(r.ctx, "s1"); err != nil || len(workers) != 0 {
			t.Fatal("retired during transfer", workers, err)
		}
	}
	out, problem := r.actions.AccountsRefresh(r.ctx, owner, req)
	if problem != nil || out.Unavailable != 1 || len(f.restored) != 1 {
		t.Fatal(problem, out, f.restored)
	}
	if _, err := r.st.SessionConversation(r.ctx, "s1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("resurrected a cleared session", err)
	}
	if a, err := r.st.AgentConversation(r.ctx, "s1", "wf-key"); err != nil || a.Activation != old {
		t.Fatal("reported a missing agent as restored", err, a)
	}
	workers, err := r.st.RetiringWorkers(r.ctx, "s1")
	if err != nil || !slices.ContainsFunc(workers, func(w store.RuntimeWorker) bool {
		return w.Generation == "session-gen" && w.Activation.Generation == out.Generation
	}) {
		t.Fatal("not retiring orphan on successor", err, workers)
	}
}

func TestRefreshInterruptedLaunchKeepsExpectedWorkers(t *testing.T) {
	for _, provider := range []contract.AccountProvider{contract.ProviderAnthropic, contract.ProviderAgy} {
		setup := refreshRig
		if provider == contract.ProviderAgy {
			setup = agyRefreshRig
		}
		for _, at := range []string{"before stop", "after stop", "before start", "after start"} {
			t.Run(string(provider)+"/"+at, func(t *testing.T) {
				r, f, req := setup(t)
				old := f.names[provider]
				seedRefreshWorkers(t, r, old)
				f.crashAt = at + " " + string(req.Account)
				done := make(chan struct{})
				go func() { defer close(done); r.actions.AccountsRefresh(r.ctx, owner, req) }()
				<-done
				if !f.crashed || len(f.finished) != 0 {
					t.Fatal("did not protect source")
				}
				f.crashAt = ""
				f.check = func([]private.RefreshWorker) ([]private.RefreshWorker, error) {
					t.Fatal("reclassified required workers during recovery")
					return nil, nil
				}
				sqlExec(t, r.st, `DELETE FROM agent_conversations`)
				pending, err := r.actions.RecoverProviderSwitches(r.ctx)
				if err != nil || !slices.Equal(pending, []private.Activation{old}) || r.actions.recoverLostRuntime(r.ctx, old) {
					t.Fatal(err, pending)
				}
				if (len(f.aborted) == 1) != strings.Contains(at, "start") || !slices.Equal(f.finished, []private.Activation{old}) || len(f.restored) != 1 || f.restored[0].Generation != "session-gen" {
					t.Fatal(f.aborted, f.finished, f.restored)
				}
				if c, err := r.st.SessionConversation(r.ctx, "s1"); err != nil || c.Generation != "session-gen" || c.Activation != f.names[old.Provider] || c.Activation == old {
					t.Fatal(c, err)
				}
			})
		}
	}
}

func TestRefreshRetriesTransientLaunchFromOriginalSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, f, req := refreshRig(t)
		old := f.names[contract.ProviderAnthropic]
		seedRefreshWorkers(t, r, old)
		attempts := 0
		f.probe = func(call string) {
			if call == "start a" {
				attempts++
				f.failStart = attempts == 1
				if len(f.finished) != 0 {
					t.Error("discarded refresh source before retry")
				}
			}
		}
		if _, problem := r.actions.AccountsRefresh(r.ctx, owner, req); problem == nil || !strings.Contains(problem.Message, "automatically") {
			t.Fatal(problem)
		}
		// Wait for the actual recovery worker. It can win the switch lock
		// immediately or wait for the ordinary retry cooldown.
		r.actions.healWG.Wait()
		snapshot, err := r.st.ProviderActivations(r.ctx)
		row := snapshot.Providers[old.Provider]
		if err != nil || !row.Serving() || attempts != 2 || len(f.aborted) != 1 || row.Generation <= f.aborted[0].Generation || len(f.restored) != 2 || !slices.Equal(f.finished, []private.Activation{old}) {
			t.Fatal(err, row, f.calls, f.aborted, f.finished, f.restored)
		}
	})
}

func TestRefreshAbandonmentRequiresExplicitChoice(t *testing.T) {
	for _, action := range []string{"retry", "switch", "recreate held", "recreate active"} {
		t.Run(action, func(t *testing.T) {
			r, f, req := refreshRig(t)
			old := f.names[contract.ProviderAnthropic]
			seedRefreshWorkers(t, r, old)
			if action != "recreate active" {
				f.refuseStart = true
				if _, problem := r.actions.AccountsRefresh(r.ctx, owner, req); problem == nil || len(f.finished) != 0 {
					t.Fatal(problem, f.finished)
				}
				f.refuseStart = false
			}
			switch action {
			case "retry":
				if _, problem := r.activate("a"); problem != nil {
					t.Fatal(problem)
				}
			case "switch":
				if _, problem := r.activate("b"); problem != nil {
					t.Fatal(problem)
				}
				if _, problem := r.activate("a"); problem != nil {
					t.Fatal(problem)
				}
			default:
				f.check = func([]private.RefreshWorker) ([]private.RefreshWorker, error) {
					t.Fatal("recreation attempted import")
					return nil, nil
				}
				if out, problem := r.actions.AccountsRefresh(r.ctx, owner, contract.AccountsRefreshRequest{Account: "a", Recreate: true}); problem != nil || out.Generation != old.Generation || len(f.finished) != 0 {
					t.Fatal(problem, out, f.finished)
				}
				req.Recreate = true
				if _, problem := r.actions.AccountsRefresh(r.ctx, owner, req); problem != nil {
					t.Fatal(problem)
				}
			}
			current, err := r.st.SessionConversation(r.ctx, "s1")
			if err != nil || (current.Activation == f.names[old.Provider]) != (action == "retry") || f.names[old.Provider] == old || rows(t, r.st, `SELECT count(*) FROM provider_refreshes`) != 0 {
				t.Fatal(err, current, f.names)
			}
			if action != "recreate active" && !slices.Equal(f.finished, []private.Activation{old}) {
				t.Fatal("source cleanup", f.finished)
			}
		})
	}
}

func TestRefreshAbandonmentNeverBypassesThePublishedReceipt(t *testing.T) {
	r, f, req := refreshRig(t)
	old := f.names[contract.ProviderAnthropic]
	f.missingReceipt = true
	if _, problem := r.actions.AccountsRefresh(r.ctx, owner, req); problem == nil {
		t.Fatal("refreshed without a receipt")
	}
	req.Recreate = true
	if _, problem := r.actions.AccountsRefresh(r.ctx, owner, req); problem == nil {
		t.Fatal("recreated without a receipt")
	}
	if _, problem := r.activate("b"); problem == nil || len(f.calls) != 0 || len(f.finished) != 0 {
		t.Fatal("removed an unverified runtime", problem, f.calls, f.finished)
	}
	f.missingReceipt = false
	f.failStart = true
	if _, problem := r.activate("b"); problem == nil || !slices.Equal(f.finished, []private.Activation{old}) {
		t.Fatal("did not retire the abandoned source", problem, f.finished)
	}
}

func agyRefreshRig(t *testing.T) (*gateRig, *refreshRuntimes, contract.AccountsRefreshRequest) {
	t.Helper()
	r, id := newAgyGateRig(t)
	a := r.actions
	a.service.runtime.ctx = t.Context()
	f := &refreshRuntimes{fakeRuntimes: r.runtimes}
	a.SetProviderRuntimes(f, contract.HarnessAgy)
	if _, p := r.activate(id); p != nil {
		t.Fatal(p)
	}
	a.credentials = func(context.Context) ([]model.Credential, error) { t.Fatal("looked up agy in proxy"); return nil, nil }
	f.calls = nil
	return r, f, contract.AccountsRefreshRequest{Account: id, Generation: f.names[contract.ProviderAgy].Generation, Confirm: true}
}

func TestRefreshAgyRequiresExclusiveSignIn(t *testing.T) {
	for _, recreate := range []bool{false, true} {
		r, f, confirm := agyRefreshRig(t)
		a := r.actions
		confirm.Recreate = recreate
		preview := contract.AccountsRefreshRequest{Account: confirm.Account, Recreate: recreate}
		if out, p := a.AccountsRefresh(r.ctx, owner, preview); p != nil || out.Generation != confirm.Generation || out.Account != confirm.Account {
			t.Fatal(out, p)
		}
		end, ok := a.service.AgyExclusive()
		if !ok {
			t.Fatal("preview retained lock")
		}
		for _, req := range []contract.AccountsRefreshRequest{preview, confirm} {
			if _, p := a.AccountsRefresh(r.ctx, owner, req); p == nil || p.Code != contract.ErrConflict || !strings.Contains(p.Message, errAgyBusy.Error()) {
				t.Fatal(p)
			}
		}
		end()
		token := a.service.layout.HostAgyToken(string(confirm.Account))
		if err := os.Remove(token); err != nil {
			t.Fatal(err)
		}
		if _, p := a.AccountsRefresh(r.ctx, owner, confirm); p == nil || p.Code != contract.ErrConflict || len(f.calls) != 0 {
			t.Fatal(p, f.calls)
		}
		writeFile(t, token, "fixture")
		f.probe = func(call string) {
			if release, ok := a.service.AgyExclusive(); ok {
				release()
				t.Errorf("not exclusive during %s", call)
			}
		}
		if out, p := a.AccountsRefresh(r.ctx, owner, confirm); p != nil || out.Generation <= confirm.Generation || len(f.calls) != 2 {
			t.Fatal(out, p, f.calls)
		}
	}
}

func TestRefreshAgyExplicitRecreateAbandonsHeldTransfer(t *testing.T) {
	r, f, req := agyRefreshRig(t)
	old := f.names[contract.ProviderAgy]
	seedRefreshWorkers(t, r, old)
	f.refuseStart = true
	if _, p := r.actions.AccountsRefresh(r.ctx, owner, req); p == nil {
		t.Fatal("unsafe transfer succeeded")
	}
	f.refuseStart = false
	if _, p := r.actions.AccountsRefresh(r.ctx, owner, req); p == nil || p.Code != contract.ErrConflict || len(f.finished) != 0 {
		t.Fatal(p, f.finished)
	}
	req.Recreate = true
	if out, p := r.actions.AccountsRefresh(r.ctx, owner, req); p != nil || out.Generation <= old.Generation || len(f.restored) != 0 || !slices.Equal(f.finished, []private.Activation{old}) {
		t.Fatal(out, p, f.finished)
	}
}

func TestRefreshCustomPiG(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	const custom contract.AccountProvider = "custom-example"
	sqlExec(t, r.st, `UPDATE accounts SET provider=? WHERE id='z'`, custom)
	a := r.actions
	a.service.runtime.ctx = t.Context()
	f := &refreshRuntimes{fakeRuntimes: r.runtimes}
	a.SetProviderRuntimes(f, contract.HarnessPig)
	if _, p := r.activate("z"); p != nil {
		t.Fatal(p)
	}
	for _, recreate := range []bool{false, true} {
		req := contract.AccountsRefreshRequest{Account: "z", Recreate: recreate}
		out, p := a.AccountsRefresh(r.ctx, owner, req)
		if p != nil || out.Generation != f.names[custom].Generation {
			t.Fatal(out, p)
		}
		req.Generation, req.Confirm = out.Generation, true
		if next, p := a.AccountsRefresh(r.ctx, owner, req); p != nil || next.Generation <= out.Generation || next.Generation != f.names[custom].Generation {
			t.Fatal(next, p)
		}
	}
}

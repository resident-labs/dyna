package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

type refreshRuntimes struct {
	*fakeRuntimes
	published      []private.Activation
	missingReceipt bool
}

func (f *refreshRuntimes) StopPublished(ctx context.Context, a private.Activation) error {
	f.published = append(f.published, a)
	if f.missingReceipt {
		return errors.New("missing runtime receipt")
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
	fresh := dispatch("fresh")
	if fresh.Conversation.Generation == first.Conversation.Generation || fresh.Conversation.Activation != next || !strings.Contains(fresh.Conversation.Recovery, "Last turn: first.") {
		t.Fatalf("expected fresh conversation on replacement: %+v", fresh)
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
	for _, failure := range []string{"missing receipt", "failed start"} {
		t.Run(failure, func(t *testing.T) {
			r, f, req := refreshRig(t)
			old := f.names[contract.ProviderAnthropic]
			f.missingReceipt = failure == "missing receipt"
			f.failStart = !f.missingReceipt
			if _, p := r.actions.AccountsRefresh(r.ctx, owner, req); p == nil {
				t.Fatal("reported success")
			}
			snap, err := r.st.ProviderActivations(r.ctx)
			row := snap.Providers[old.Provider]
			if err != nil || row.State != contract.ProviderHeld || row.Activation != old || len(f.published) != 1 || f.missingReceipt && (row.Live != old || len(f.calls) != 0) || f.failStart && row.Live.Account != "" {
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

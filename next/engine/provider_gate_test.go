package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

// fakeRuntimes is a supervisor with one fixed runtime name per provider, as runtime-host's: Start refuses while the name is
// taken, and Stop of an activation succeeds when the name is empty or holds it, and refuses while another holds it. It records
// the calls, fails the steps a test names, and at crashAt ("before start b", "after stop a") ends the calling goroutine there,
// as an engine that stopped at that point. probe, if set, runs at every Start and Stop.
type fakeRuntimes struct {
	mu        sync.Mutex
	calls     []string
	names     map[contract.AccountProvider]private.Activation
	started   []private.Activation
	failStart bool
	failStop  bool
	revoked   []private.Activation
	crashAt   string
	crashed   bool
	probe     func(call string)
}

// call records one call and ends the goroutine if the test crashes it before or after it.
func (f *fakeRuntimes) call(name string, effect func() error) error {
	if f.probe != nil {
		f.probe(name)
	}
	f.mu.Lock()
	f.calls = append(f.calls, name)
	crash := f.crashAt
	f.mu.Unlock()
	if crash == "before "+name {
		f.crashed = true
		runtime.Goexit()
	}
	f.mu.Lock()
	err := effect()
	f.mu.Unlock()
	if crash == "after "+name {
		f.crashed = true
		runtime.Goexit()
	}
	return err
}

func (f *fakeRuntimes) Start(_ context.Context, a private.Activation) error {
	return f.call("start "+string(a.Account), func() error {
		if f.failStart {
			return errors.New("fixture start failure")
		}
		if taken, ok := f.names[a.Provider]; ok {
			return fmt.Errorf("the provider's runtime name is taken by %s generation %d", taken.Account, taken.Generation)
		}
		f.names[a.Provider] = a
		f.started = append(f.started, a)
		return nil
	})
}

func (f *fakeRuntimes) Revoke(a private.Activation) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked = append(f.revoked, a)
}

func (f *fakeRuntimes) StopPublished(ctx context.Context, a private.Activation) error {
	return f.Stop(ctx, a)
}

func (f *fakeRuntimes) Stop(_ context.Context, a private.Activation) error {
	return f.call("stop "+string(a.Account), func() error {
		if f.failStop {
			return errors.New("fixture stop failure")
		}
		taken, ok := f.names[a.Provider]
		if ok && taken != a {
			return fmt.Errorf("the provider's runtime name is taken by %s generation %d", taken.Account, taken.Generation)
		}
		delete(f.names, a.Provider)
		return nil
	})
}

type gateRig struct {
	t        *testing.T
	ctx      context.Context
	st       *store.Store
	actions  *AccountActions
	runtimes *fakeRuntimes
	sessions map[contract.SessionID]store.Session
}

const gateProfiles = `{
  "opus": {"provider": "anthropic", "model": "claude-opus", "allowedModels": ["claude-opus"], "thinking": "high"},
  "glm": {"provider": "openai", "model": "glm-5.3", "allowedModels": ["glm-5.3"], "thinking": "high"}
}`

// newGateRig has two Claude accounts (b serves only room "other"), a z.ai and an OpenCode Go key that both serve glm-5.3,
// and sessions: s1 and s3 in room r, s2 in room other.
func newGateRig(t *testing.T, profiles string) *gateRig {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	path := filepath.Join(t.TempDir(), "profiles.json")
	if err := os.WriteFile(path, []byte(profiles), 0600); err != nil {
		t.Fatal(err)
	}
	config, err := LoadProfiles(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := st.Read().ExecContext(ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	for _, auth := range []store.ProxyAuth{{ID: "pa", Provider: "claude"}, {ID: "pb", Provider: "claude"}, {ID: "pz", Provider: "openai-compatible-zai"}, {ID: "po", Provider: "openai-compatible-opencode-go"}} {
		auth.Record = []byte("{}")
		if err := st.SaveProxyAuth(ctx, auth, true); err != nil {
			t.Fatal(err)
		}
	}
	for _, bind := range []struct {
		id, proxy string
		provider  contract.AccountProvider
	}{{"a", "pa", contract.ProviderAnthropic}, {"b", "pb", contract.ProviderAnthropic}, {"z", "pz", contract.ProviderZAI}, {"o", "po", contract.ProviderOpencodeGo}} {
		if err := st.BindAccount(ctx, contract.AccountID(bind.id), bind.proxy, bind.provider, "label "+bind.id); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('r','r',0,1,1),('other','other',0,1,1);
 INSERT INTO sessions(id,room,name,profile,state,goal,created_at) VALUES('s1','r','one','opus','open','',1),('s2','other','two','opus','open','',2),('s3','r','three','glm','open','',3);
 INSERT INTO boxes(id,session,image,size,state,reason,slice,created_at,updated_at,harness) VALUES('b1','s1','','agent','ready','','',0,0,'pig'),('b2','s2','','agent','ready','','',0,0,'pig'),('b3','s3','','agent','ready','','',0,0,'pig')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetAccountRooms(ctx, "b", []contract.RoomID{"other"}, nil); err != nil {
		t.Fatal(err)
	}
	service := New(st, nil, config, time.Now)
	service.SetLayout(box.Layout{Data: t.TempDir()})
	actions := service.providerGate
	actions.credentials = func(context.Context) ([]model.Credential, error) {
		return []model.Credential{
			{ID: "pa", State: model.CredentialConnected, Models: []string{"claude-opus"}},
			{ID: "pb", State: model.CredentialConnected, Models: []string{"claude-opus"}},
			{ID: "pz", State: model.CredentialConnected, Models: []string{"glm-5.3"}},
			{ID: "po", State: model.CredentialConnected, Models: []string{"glm-5.3"}},
		}, nil
	}
	runtimes := &fakeRuntimes{names: map[contract.AccountProvider]private.Activation{}}
	actions.SetProviderRuntimes(runtimes, contract.HarnessPig)
	actions.switchWait, actions.switchPoll = 200*time.Millisecond, 10*time.Millisecond
	r := &gateRig{t: t, ctx: ctx, st: st, actions: actions, runtimes: runtimes, sessions: map[contract.SessionID]store.Session{}}
	for _, id := range []contract.SessionID{"s1", "s2", "s3"} {
		session, err := st.Session(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		r.sessions[id] = session
	}
	return r
}

func (r *gateRig) activate(account contract.AccountID) (contract.AccountsActivateResponse, *contract.Error) {
	r.t.Helper()
	return r.actions.AccountsActivate(r.ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.AccountsActivateRequest{Account: account, Confirm: true})
}

func (r *gateRig) admit(session contract.SessionID) store.Admission {
	r.t.Helper()
	profile := r.sessions[session].Profile
	choice, _, err := r.actions.service.profiles.Model(profile)
	if err != nil {
		r.t.Fatal(err)
	}
	// The catalog is warm in the engine by the time anything is governed; the cold case has its own test.
	if _, err := r.actions.catalog(r.ctx); err != nil {
		r.t.Fatal(err)
	}
	admission, err := r.actions.admitModel(r.ctx, r.sessions[session], admitTarget{Profile: profile, Model: choice, Harness: r.actions.service.profiles.Harness(profile), AccountProvider: r.actions.service.profiles.ModelProvider(choice.ID)})
	if err != nil {
		r.t.Fatal(err)
	}
	return admission
}

// grant asks the session's route for model's credentials, bound to bound.
func (r *gateRig) grant(session contract.SessionID, bound *private.Activation, id string) (model.Grant, *model.RouteError) {
	grant, refusal := r.actions.ModelPolicy(r.sessions[session].ID, r.sessions[session].Room, bound)(r.ctx, id)
	if grant.Done != nil {
		grant.Done()
	}
	return grant, refusal
}

func refused(t *testing.T, refusal *model.RouteError, code string) {
	t.Helper()
	if refusal == nil || refusal.Code != code {
		t.Fatalf("want refusal %s, got %+v", code, refusal)
	}
}

// Before any activation nothing changes: no admission is held or bound, and the route offers the room's accounts as before.
func TestLegacyProvidersKeepTheirRoute(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	if a := r.admit("s1"); a.Hold != "" || a.Activation != (private.Activation{}) || a.Model.ID != "claude-opus" {
		t.Fatalf("legacy admission: %+v", a)
	}
	grant, refusal := r.grant("s1", nil, "claude-opus")
	if refusal != nil || !slices.Equal(grant.Eligible, []string{"pa", "po", "pz"}) {
		t.Fatalf("legacy route changed: %+v %+v", grant, refusal)
	}
	if err := r.st.SetSessionAccountPin(r.ctx, "s1", "a"); err != nil {
		t.Fatal(err)
	}
	if grant, _ := r.grant("s1", nil, "claude-opus"); grant.Pinned != "pa" {
		t.Fatalf("the owner's choice no longer reaches a legacy provider: %+v", grant)
	}
}

// Activating a provider routes its models to exactly the active account and only for conversations bound to the current
// activation. A switch stops the old runtime before it starts the new one; A → B → A gets a third generation, and nothing
// bound to an older one is served. A room the new account does not serve is held, not given another account.
func TestActivationRoutesOneAccountAndSwitchesInOrder(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	out, problem := r.actions.AccountsActivate(r.ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.AccountsActivateRequest{Account: "b"})
	if problem != nil || len(out.Sessions) != 2 || out.Sessions[0].Hold != contract.ProviderHoldRoomDenied || out.Sessions[1].Hold != "" || len(r.runtimes.calls) != 0 {
		t.Fatalf("preview: %+v %v, runtimes %v", out, problem, r.runtimes.calls)
	}
	if a := r.admit("s1"); a.Activation != (private.Activation{}) {
		t.Fatalf("a preview changed the activation: %+v", a)
	}
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	first := r.admit("s1")
	if first.Hold != "" || first.Activation.Account != "a" || first.Activation.Provider != contract.ProviderAnthropic {
		t.Fatalf("admission after activation: %+v", first)
	}
	refused(t, second(r.grant("s1", nil, "claude-opus")), "unbound_conversation")
	grant, refusal := r.grant("s1", &first.Activation, "claude-opus")
	if refusal != nil || !slices.Equal(grant.Eligible, []string{"pa"}) || grant.Pinned != "" || grant.Preferred != nil {
		t.Fatalf("the governed route offers more than the active account: %+v %+v", grant, refusal)
	}
	// glm-5.3 has no governed provider: it keeps choosing among the providers not governed, never a Claude account.
	if grant, refusal := r.grant("s3", nil, "glm-5.3"); refusal != nil || !slices.Equal(grant.Eligible, []string{"po", "pz"}) {
		t.Fatalf("legacy model: %+v %+v", grant, refusal)
	}

	if _, problem := r.activate("b"); problem != nil {
		t.Fatal(problem)
	}
	if !slices.Equal(r.runtimes.calls, []string{"start a", "stop a", "start b"}) {
		t.Fatalf("runtime order: %v", r.runtimes.calls)
	}
	refused(t, second(r.grant("s1", &first.Activation, "claude-opus")), "activation_changed")
	if a := r.admit("s1"); a.Hold != contract.ProviderHoldRoomDenied {
		t.Fatalf("room r is not served by b, so s1 must wait: %+v", a)
	}
	toB := r.admit("s2")
	if grant, refusal := r.grant("s2", &toB.Activation, "claude-opus"); refusal != nil || !slices.Equal(grant.Eligible, []string{"pb"}) {
		t.Fatalf("after the switch: %+v %+v", grant, refusal)
	}

	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	back := r.admit("s1")
	if back.Activation.Account != "a" || back.Activation.Generation <= toB.Activation.Generation || back.Activation == first.Activation {
		t.Fatalf("A again must be a new generation: %+v after %+v", back.Activation, first.Activation)
	}
	refused(t, second(r.grant("s1", &first.Activation, "claude-opus")), "activation_changed")
	if len(r.runtimes.names) != 1 || r.runtimes.names[contract.ProviderAnthropic] != back.Activation {
		t.Fatalf("runtimes left running: %v", r.runtimes.names)
	}
}

// A runtime that does not start holds the provider: nothing is admitted or served until a run of the switch finishes it,
// which stops what the held run may have started and the old activation's runtime before it starts again.
func TestFailedStartHoldsTheProvider(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	old := r.admit("s1").Activation
	r.runtimes.failStart = true
	out, problem := r.activate("b")
	if problem == nil || out.Activation == nil || out.Activation.State != contract.ProviderHeld || out.Activation.Detail == "" {
		t.Fatalf("a failed start did not hold: %+v %v", out.Activation, problem)
	}
	if a := r.admit("s2"); a.Hold != contract.ProviderHoldSwitching {
		t.Fatalf("a held provider admitted work: %+v", a)
	}
	refused(t, second(r.grant("s2", &old, "claude-opus")), "provider_switching")
	listed, problem := r.actions.AccountsList(r.ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.AccountsListRequest{})
	if problem != nil || len(listed.Activations) != 1 || listed.Activations[0].State != contract.ProviderHeld || listed.Activations[0].Target != "b" {
		t.Fatalf("the owner cannot see the held switch: %+v %v", listed.Activations, problem)
	}
	r.runtimes.failStart = false
	r.runtimes.calls = nil
	if _, problem := r.activate("b"); problem != nil {
		t.Fatal(problem)
	}
	// The old runtime was stopped before the failed start, and the failed one confirmed gone after it: nothing is left to stop.
	if !slices.Equal(r.runtimes.calls, []string{"start b"}) {
		t.Fatalf("a rerun after a confirmed stop: %v", r.runtimes.calls)
	}
}

// A runtime the engine cannot vouch for holds its provider until the owner switches again, even to the same account, which
// stops it and starts a fresh generation. A hold for a stale activation changes nothing.
func TestHoldActivationUntilTheOwnerSwitchesAgain(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	bound := r.admit("s1").Activation
	stale := bound
	stale.Generation--
	if err := r.actions.HoldActivation(r.ctx, stale, "fixture"); err != nil {
		t.Fatal(err)
	}
	if a := r.admit("s1"); a.Hold != "" {
		t.Fatalf("a stale hold held: %+v", a)
	}
	if err := r.actions.HoldActivation(r.ctx, bound, "conversation retirement unconfirmed"); err != nil {
		t.Fatal(err)
	}
	if a := r.admit("s1"); a.Hold != contract.ProviderHoldSwitching {
		t.Fatalf("held provider admitted: %+v", a)
	}
	refused(t, second(r.grant("s1", &bound, "claude-opus")), "provider_switching")
	if !slices.Equal(r.runtimes.revoked, []private.Activation{bound}) {
		t.Fatalf("a hold must revoke the runtime's open links: %v", r.runtimes.revoked)
	}
	r.runtimes.calls = nil
	r.heldThroughout(bound)
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	r.runtimes.probe = nil
	fresh := r.admit("s1").Activation
	if !slices.Equal(r.runtimes.calls, []string{"stop a", "start a"}) || fresh.Generation <= bound.Generation {
		t.Fatalf("rerun: %v, generation %d after %d", r.runtimes.calls, fresh.Generation, bound.Generation)
	}
}

// A runtime that cannot be verified gone holds the provider and never starts the new one: two never run at once.
func TestUnverifiedStopNeverStartsTheNewAccount(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	r.runtimes.failStop = true
	if _, problem := r.activate("b"); problem == nil {
		t.Fatal("a switch whose old runtime did not stop succeeded")
	}
	if slices.Contains(r.runtimes.calls, "start b") {
		t.Fatalf("the new runtime started beside the old: %v", r.runtimes.calls)
	}
	// The next switch stops the old runtime first, and while it still cannot, changes nothing.
	read, err := r.st.ProviderActivations(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	held := read.Providers[contract.ProviderAnthropic]
	r.runtimes.calls = nil
	if _, problem := r.activate("b"); problem == nil {
		t.Fatal("a switch began over a runtime that may still run")
	}
	if now, err := r.st.ProviderActivations(r.ctx); err != nil || now.Providers[contract.ProviderAnthropic] != held {
		t.Fatalf("a refused reconcile changed the row: %+v, was %+v (%v)", now.Providers[contract.ProviderAnthropic], held, err)
	}
	r.runtimes.failStop = false
	r.runtimes.calls = nil
	if _, problem := r.activate("b"); problem != nil {
		t.Fatal(problem)
	}
	if !slices.Equal(r.runtimes.calls, []string{"stop a", "start b"}) {
		t.Fatalf("after the stop could be confirmed: %v", r.runtimes.calls)
	}
}

// crashActivate runs a switch to account that ends at the supervisor call at, as an engine that stopped there, and the
// engine's next start: recovery over the same store, with the supervisor's runtimes as the crash left them.
func (r *gateRig) crashActivate(account contract.AccountID, at string) {
	r.t.Helper()
	r.runtimes.crashAt = at
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.activate(account)
	}()
	<-done
	r.runtimes.crashAt = ""
	if !r.runtimes.crashed {
		r.t.Fatalf("the switch never reached %s", at)
	}
	r.runtimes.crashed = false
	if err := r.st.RecoverProviderSwitches(r.ctx, time.Now()); err != nil {
		r.t.Fatal(err)
	}
}

// heldThroughout makes every supervisor call check that the provider's old activation serves nothing: not bound, not on the
// owner's route, not to the runtime's egress.
func (r *gateRig) heldThroughout(old private.Activation) {
	r.runtimes.probe = func(call string) {
		if serves, err := r.st.ActivationServes(r.ctx, old); err != nil || serves {
			r.t.Errorf("at %s the old activation serves: %v %v", call, serves, err)
		}
		if _, refusal := r.grant("s1", &old, "claude-opus"); refusal == nil {
			r.t.Errorf("at %s a conversation bound to the old activation was served", call)
		}
		if grant, refusal := r.actions.LocalPolicy()(r.ctx, "claude-opus"); refusal == nil {
			grant.Done()
			r.t.Errorf("at %s the owner's route was served", call)
		}
	}
}

// An engine that stops anywhere in a switch leaves the provider held with the one runtime that may still run recorded. The
// next switch stops that runtime, and only it, before anything else; it never starts a generation twice, and the held
// account serves nothing throughout. A second stop inside that reconcile leaves it to the switch after.
func TestCrashedSwitchStopsOnlyTheRecordedRuntime(t *testing.T) {
	for _, c := range []struct {
		name, crash, again string
	}{
		{name: "after the new runtime started", crash: "after start b"},
		{name: "after the new runtime was recorded, before it started", crash: "before start b"},
		{name: "after the old runtime stopped, before it was recorded stopped", crash: "after stop a"},
		{name: "again inside the reconcile's stop", crash: "after start b", again: "before stop b"},
		{name: "again after the reconcile's stop took effect", crash: "after start b", again: "after stop b"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newGateRig(t, gateProfiles)
			if _, problem := r.activate("a"); problem != nil {
				t.Fatal(problem)
			}
			old := r.admit("s1").Activation
			r.crashActivate("b", c.crash)
			read, err := r.st.ProviderActivations(r.ctx)
			if err != nil {
				t.Fatal(err)
			}
			row := read.Providers[contract.ProviderAnthropic]
			if row.State != contract.ProviderHeld || row.Live.Account == "" {
				t.Fatalf("the crash left %+v", row)
			}
			live := row.Live
			r.heldThroughout(old)
			if c.again != "" {
				r.crashActivate("a", c.again)
				if now, err := r.st.ProviderActivations(r.ctx); err != nil || now.Providers[contract.ProviderAnthropic].Live != live {
					t.Fatalf("a crash inside the reconcile lost the runtime to stop: %+v (%v)", now.Providers[contract.ProviderAnthropic], err)
				}
			}
			r.runtimes.calls = nil
			r.runtimes.started = nil
			if _, problem := r.activate("b"); problem != nil {
				t.Fatal(problem)
			}
			if want := []string{"stop " + string(live.Account), "start b"}; !slices.Equal(r.runtimes.calls, want) {
				t.Fatalf("calls %v, want %v", r.runtimes.calls, want)
			}
			if len(r.runtimes.started) != 1 || r.runtimes.started[0].Generation <= live.Generation {
				t.Fatalf("a generation started twice: %+v after %+v", r.runtimes.started, live)
			}
			r.runtimes.probe = nil
			if got := r.admit("s2").Activation; got != r.runtimes.started[0] {
				t.Fatalf("published %+v, started %+v", got, r.runtimes.started[0])
			}
		})
	}
}

// A start that fails and whose stop fails too leaves the attempt recorded: the next switch stops it first, and while it
// cannot, changes nothing.
func TestFailedStartAndStopKeepTheAttemptToStop(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	r.runtimes.failStart = true
	r.activate("b")
	r.runtimes.failStart = false
	read, err := r.st.ProviderActivations(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if row := read.Providers[contract.ProviderAnthropic]; row.State != contract.ProviderHeld || row.Live.Account != "" {
		t.Fatalf("a failed start confirmed gone: %+v", row)
	}
	// Now the start fails and the stop after it cannot confirm it gone.
	r.runtimes.failStart, r.runtimes.failStop = true, true
	r.activate("b")
	r.runtimes.failStart = false
	read, err = r.st.ProviderActivations(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	attempt := read.Providers[contract.ProviderAnthropic].Live
	if attempt.Account != "b" {
		t.Fatalf("the unconfirmed attempt is not recorded: %+v", read.Providers[contract.ProviderAnthropic])
	}
	r.runtimes.calls = nil
	if _, problem := r.activate("a"); problem == nil || !slices.Equal(r.runtimes.calls, []string{"stop b"}) {
		t.Fatalf("a switch went on past an unconfirmed attempt: %v, calls %v", problem, r.runtimes.calls)
	}
	r.runtimes.failStop = false
	r.runtimes.calls = nil
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	if !slices.Equal(r.runtimes.calls, []string{"stop b", "start a"}) {
		t.Fatalf("calls %v", r.runtimes.calls)
	}
}

// The owner's choice of another account of a governed provider holds the session; Dyna never overrides it.
func TestPinOnAnotherAccountHolds(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	if err := r.st.SetSessionAccountPin(r.ctx, "s2", "b"); err != nil {
		t.Fatal(err)
	}
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	a := r.admit("s2")
	if a.Hold != contract.ProviderHoldPinConflict {
		t.Fatalf("pin overridden: %+v", a)
	}
	bound := r.admit("s1").Activation
	refused(t, second(r.grant("s2", &bound, "claude-opus")), "account_pinned")
}

// A model two providers serve is held once either is governed, until a profile names its provider.
func TestAmbiguousModelIsHeldUntilAProfileNamesItsProvider(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	out, problem := r.activate("z")
	if problem != nil || !slices.Equal(out.Ambiguous, []string{"glm-5.3"}) || len(out.Sessions) != 1 || out.Sessions[0].Hold != contract.ProviderHoldAmbiguous {
		t.Fatalf("activation preview: %+v %v", out, problem)
	}
	if a := r.admit("s3"); a.Hold != contract.ProviderHoldAmbiguous {
		t.Fatalf("ambiguous model admitted: %+v", a)
	}
	refused(t, second(r.grant("s3", nil, "glm-5.3")), "model_ambiguous")
	refused(t, second(r.actions.LocalPolicy()(r.ctx, "glm-5.3")), "model_ambiguous")

	named := newGateRig(t, `{
  "glm": {"provider": "openai", "model": "glm-5.3", "allowedModels": ["glm-5.3"], "thinking": "high", "accountProvider": "zai"}
}`)
	if _, problem := named.activate("z"); problem != nil {
		t.Fatal(problem)
	}
	a := named.admit("s3")
	if a.Hold != "" || a.Activation.Account != "z" {
		t.Fatalf("named provider: %+v", a)
	}
	if grant, refusal := named.grant("s3", &a.Activation, "glm-5.3"); refusal != nil || !slices.Equal(grant.Eligible, []string{"pz"}) {
		t.Fatalf("named provider route: %+v %+v", grant, refusal)
	}
}

// A request running on the old account holds the switch for up to its bound; then the switch ends it before it stops the
// old runtime. While the provider drains, its bound conversations go on and nothing new is admitted.
func TestSwitchDrainsThenEndsRunningRequests(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	bound := r.admit("s1").Activation
	grant, refusal := r.actions.ModelPolicy(r.sessions["s1"].ID, r.sessions["s1"].Room, &bound)(r.ctx, "claude-opus")
	if refusal != nil {
		t.Fatal(refusal)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.activate("b")
	}()
	deadline := time.Now().Add(5 * time.Second)
	for r.admit("s2").Hold != contract.ProviderHoldSwitching {
		if time.Now().After(deadline) {
			t.Fatal("the switch never closed admission")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, refusal := r.grant("s1", &bound, "claude-opus"); refusal != nil && refusal.Code != "provider_switching" {
		t.Fatalf("a running conversation was refused while draining: %+v", refusal)
	}
	select {
	case <-grant.Context.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the running request was never ended")
	}
	if slices.Contains(r.runtimes.calls, "stop a") && grant.Context.Err() == nil {
		t.Fatal("the old runtime stopped under a running request")
	}
	grant.Done()
	<-done
	if !slices.Equal(r.runtimes.calls, []string{"start a", "stop a", "start b"}) {
		t.Fatalf("runtime order: %v", r.runtimes.calls)
	}
}

// A first switch cannot drain a legacy model between calls. It refuses
// while any request has a grant that could serve the provider.
func TestFirstActivationWaitsForLegacyRequests(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	if err := r.st.SetAccountRooms(r.ctx, "a", []contract.RoomID{"other"}, nil); err != nil {
		t.Fatal(err)
	}
	claude, refusal := r.actions.ModelPolicy(r.sessions["s2"].ID, r.sessions["s2"].Room, nil)(r.ctx, "claude-opus")
	if refusal != nil {
		t.Fatal(refusal)
	}
	glm, refusal := r.actions.ModelPolicy(r.sessions["s3"].ID, r.sessions["s3"].Room, nil)(r.ctx, "glm-5.3")
	if refusal != nil {
		t.Fatal(refusal)
	}
	defer glm.Done()
	if _, problem := r.activate("a"); problem == nil || problem.Code != contract.ErrConflict || claude.Context.Err() != nil || len(r.runtimes.calls) != 0 {
		t.Fatalf("first activation interrupted a legacy grant: %v, %v", problem, r.runtimes.calls)
	}
	if snapshot, err := r.st.ProviderActivations(r.ctx); err != nil || snapshot.Revision != 0 || len(snapshot.Providers) != 0 {
		t.Fatalf("refusal began a switch: %+v, %v", snapshot, err)
	}
	claude.Done()
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	if glm.Context.Err() != nil {
		t.Fatal("a request on another provider was ended")
	}
}

func TestFirstActivationChecksLiveWorkAtCommit(t *testing.T) {
	const turn = `INSERT INTO turns(id,session,started_at,outcome,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens,harness,dispatched_model) VALUES('turn',?,0,'','',0,0,0,0,'pig',?)`
	const agent = `INSERT INTO agents(id,session,turn,name,state,started_at) VALUES('agent',?,'turn',?,'running',0)`
	const crew = `INSERT INTO workflow_runs(id,room,session,name,description,script,args,profiles,repo,commit_sha,image,state,started_at) VALUES('crew','r',?,'crew','','','',?,'','','','running',0)`
	const inbox = `INSERT INTO wf_runs(id,room,session,name,description,script,version,args,profiles,inbox,state,started_at) VALUES('run','r',?,'inbox','','',1,'',?,1,'idle',0)`
	for _, tc := range []struct {
		name, query, session, value string
		allowed                     bool
	}{
		{"agent", agent, "s3", "worker", false},
		{"crew", crew, "s3", `["opus"]`, false},
		{"changed profile", turn, "s3", "claude-opus", false},
		{"new profile", turn, "s1", "glm-5.3", false},
		{"unknown", turn, "s3", "retired", false},
		{"unrelated turn", turn, "s3", "glm-5.3", true},
		{"idle owner", inbox, "s1", `["glm"]`, false},
		{"idle role", inbox, "s3", `["opus"]`, false},
		{"unrelated inbox", inbox, "s3", `["glm"]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGateRig(t, gateProfiles)
			// Insert after preview but before confirmation checks the credential.
			list := r.actions.credentials
			reads := 0
			r.actions.credentials = func(ctx context.Context) ([]model.Credential, error) {
				reads++
				if reads == 2 {
					if err := r.st.Write(ctx, func(tx *sql.Tx) error {
						_, err := tx.ExecContext(ctx, tc.query, tc.session, tc.value)
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				return list(ctx)
			}
			_, problem := r.activate("a")
			if reads < 2 || (problem == nil) != tc.allowed {
				t.Fatalf("reads=%d, activation=%v", reads, problem)
			}
			if !tc.allowed {
				snapshot, err := r.st.ProviderActivations(r.ctx)
				if problem.Code != contract.ErrConflict || err != nil || snapshot.Revision != 0 || len(snapshot.Providers) != 0 || len(r.runtimes.calls) != 0 {
					t.Fatalf("refusal changed state: %v, %+v, %v, %v", problem, snapshot, err, r.runtimes.calls)
				}
			}
		})
	}
}

// A use of credentials counts on the provider of every credential it was granted, whatever models the proxy lists for them:
// a voice call's model is listed for no credential. Credentials the engine does not know are refused, never counted on no
// provider.
func TestCountedOnEveryGrantedProvider(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	if _, err := r.actions.catalog(r.ctx); err != nil {
		t.Fatal(err)
	}
	_, done, err := r.actions.countIDs(r.ctx, []string{"pa", "pz"})
	if err != nil {
		t.Fatal(err)
	}
	if r.actions.flights.count(contract.ProviderAnthropic) != 1 || r.actions.flights.count(contract.ProviderZAI) != 1 || r.actions.flights.count(contract.ProviderOpencodeGo) != 0 {
		t.Fatal("the use did not count on exactly its credentials' providers")
	}
	done()
	if _, _, err := r.actions.countIDs(r.ctx, []string{"unknown"}); err == nil {
		t.Fatal("credentials of no provider were counted")
	}
}

// A switch leaves other providers alone, and the owner's own route serves a governed provider's active account only.
func TestOtherProvidersAndTheLocalRoute(t *testing.T) {
	r := newGateRig(t, `{
  "opus": {"provider": "anthropic", "model": "claude-opus", "allowedModels": ["claude-opus"], "thinking": "high"}
}`)
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	local := r.actions.LocalPolicy()
	if grant, refusal := local(r.ctx, "claude-opus"); refusal != nil || !slices.Equal(grant.Eligible, []string{"pa"}) {
		t.Fatalf("local governed: %+v %+v", grant, refusal)
	} else {
		grant.Done()
	}
	if grant, refusal := local(r.ctx, "glm-5.3"); refusal != nil || !slices.Equal(grant.Eligible, []string{"po", "pz"}) {
		t.Fatalf("local legacy: %+v %+v", grant, refusal)
	}
	if grant, refusal := local(r.ctx, ""); refusal != nil || !slices.Equal(grant.Eligible, []string{"pa", "po", "pz"}) {
		t.Fatalf("local with no model: %+v %+v", grant, refusal)
	}
}

func second[T any](_ T, refusal *model.RouteError) *model.RouteError { return refusal }

// A web search's request counts among its provider's running requests: a switch waits for it and ends it, and a switching
// provider refuses a new one.
func TestCountedClientsJoinTheDrain(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	started := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		close(started)
		<-req.Context().Done()
	}))
	defer upstream.Close()
	clients := r.actions.CountedClients(func([]string) *http.Client { return &http.Client{Transport: http.DefaultTransport} })
	failed := make(chan error, 1)
	go func() {
		_, err := clients([]string{"pa"}).Get(upstream.URL)
		failed <- err
	}()
	<-started
	done := make(chan *contract.Error)
	go func() {
		_, problem := r.activate("b")
		done <- problem
	}()
	if err := <-failed; err == nil {
		t.Fatal("the switch did not end the running search")
	}
	if problem := <-done; problem != nil {
		t.Fatal(problem)
	}
	if !slices.Equal(r.runtimes.calls, []string{"start a", "stop a", "start b"}) {
		t.Fatalf("runtime order: %v", r.runtimes.calls)
	}
}

// A runtime conversation's model route serves only its binding's model, on its activation's account, and refuses once the
// activation is stale.
func TestConversationModelRoute(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	bound := r.admit("s1").Activation
	sockDir, err := os.MkdirTemp("/tmp", "dyna-proxy-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	proxy, err := model.NewProxy(sockDir, t.TempDir(), "invented-management-key")
	if err != nil {
		t.Fatal(err)
	}
	var eligible string
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		eligible = req.Header.Get("X-Dyna-Eligible-Auth")
		w.WriteHeader(http.StatusNoContent)
	})}
	go server.Serve(proxy.Listener)
	t.Cleanup(func() { server.Close() })
	c := private.Conversation{Session: "s1", Room: "r", Generation: "g1", Workspace: "w1", Activation: bound, Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "claude-opus"}}
	send := func(id string) int {
		w := httptest.NewRecorder()
		r.actions.ConversationModel(proxy, c, private.Pin{}).ServeHTTP(w, httptest.NewRequest("POST", "/model/v1/messages", strings.NewReader(`{"model":"`+id+`"}`)))
		return w.Code
	}
	if code := send("claude-opus"); code != http.StatusNoContent || eligible != "cGE" {
		t.Fatalf("bound model: %d, eligible %q", code, eligible)
	}
	if code := send("glm-5.3"); code != http.StatusForbidden {
		t.Fatalf("a model outside the binding: %d", code)
	}
	if _, problem := r.activate("b"); problem != nil {
		t.Fatal(problem)
	}
	if code := send("claude-opus"); code != http.StatusConflict {
		t.Fatalf("a stale activation: %d", code)
	}
}

// Right after a restart the models were never read: an admission for a governed provider is refused until a background read
// ends, which wakes the sessions with waiting work; it reads nothing on the caller's path.
func TestColdCatalogRefusesAdmissionAndLoadsInTheBackground(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	r.actions.modelsMu.Lock()
	r.actions.models = nil
	r.actions.modelsMu.Unlock()
	choice, _, _ := r.actions.service.profiles.Model("opus")
	target := admitTarget{Profile: "opus", Model: choice, Harness: contract.HarnessPig}
	if _, err := r.actions.admitModel(r.ctx, r.sessions["s1"], target); !errors.Is(err, errCatalogLoading) {
		t.Fatalf("a cold catalog admitted: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		admission, err := r.actions.admitModel(r.ctx, r.sessions["s1"], target)
		if err == nil {
			if admission.Activation.Account != "a" {
				t.Fatalf("after the load: %+v", admission)
			}
			break
		}
		if !errors.Is(err, errCatalogLoading) || time.Now().After(deadline) {
			t.Fatalf("the background load never ended: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A whole switch that runs after a policy read the activations but before it registered the request is seen: the request is
// refused, never granted the old account after the new one was published.
func TestSwitchBetweenReadAndRegistrationRefuses(t *testing.T) {
	// The owner's route reads the credentials for its catalog between its two reads of the activations; the switch runs there.
	t.Run("local", func(t *testing.T) {
		r := newGateRig(t, gateProfiles)
		if _, problem := r.activate("a"); problem != nil {
			t.Fatal(problem)
		}
		list := r.actions.credentials
		switched := false
		r.actions.credentials = func(ctx context.Context) ([]model.Credential, error) {
			if !switched {
				switched = true
				if _, problem := r.activate("b"); problem != nil {
					t.Fatal(problem)
				}
			}
			return list(ctx)
		}
		r.actions.modelsMu.Lock()
		r.actions.models = nil
		r.actions.modelsMu.Unlock()
		grant, refusal := r.actions.LocalPolicy()(r.ctx, "claude-opus")
		if !switched {
			t.Fatal("the switch did not run between the reads")
		}
		if refusal == nil {
			grant.Done()
			t.Fatalf("granted %v after the switch", grant.Eligible)
		}
		refused(t, refusal, "provider_switching")
	})
	// A legacy request granted before the provider's first activation registers after it: one of its credentials' providers
	// is governed now, and serves only conversations bound to its active account.
	t.Run("legacy", func(t *testing.T) {
		r := newGateRig(t, gateProfiles)
		snapshot, err := r.st.ProviderActivations(r.ctx)
		if err != nil {
			t.Fatal(err)
		}
		eligible, err := r.st.EligibleAccountProxyIDs(r.ctx, "r")
		if err != nil {
			t.Fatal(err)
		}
		if _, problem := r.activate("a"); problem != nil {
			t.Fatal(problem)
		}
		grant, refusal := r.actions.counted(r.ctx, snapshot, model.Grant{Eligible: eligible})
		if refusal == nil {
			grant.Done()
			t.Fatalf("granted %v after the first activation", grant.Eligible)
		}
		refused(t, refusal, "provider_switching")
		if n := r.actions.flights.count(contract.ProviderAnthropic); n != 0 {
			t.Fatalf("%d requests left counted", n)
		}
		// A legacy request granted none of the provider's accounts is not refused by it.
		grant, refusal = r.actions.counted(r.ctx, snapshot, model.Grant{Eligible: []string{"pz", "po"}})
		if refusal != nil {
			t.Fatal(refusal)
		}
		grant.Done()
	})
}

// A switch waiting on running work stops when the store closes at engine shutdown, rather than sleeping out its wait; the
// next start holds the provider.
func TestSwitchStopsAtShutdown(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	if _, problem := r.activate("a"); problem != nil {
		t.Fatal(problem)
	}
	bound := r.admit("s1").Activation
	grant, refusal := r.actions.ModelPolicy(r.sessions["s1"].ID, r.sessions["s1"].Room, &bound)(r.ctx, "claude-opus")
	if refusal != nil {
		t.Fatal(refusal)
	}
	defer grant.Done()
	r.actions.switchWait = time.Hour
	done := make(chan *contract.Error)
	go func() {
		_, problem := r.activate("b")
		done <- problem
	}()
	deadline := time.Now().Add(5 * time.Second)
	for r.admit("s2").Hold != contract.ProviderHoldSwitching {
		if time.Now().After(deadline) {
			t.Fatal("the switch never closed admission")
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.st.Close()
	select {
	case problem := <-done:
		if problem == nil || !strings.Contains(problem.Message, "engine stopped") {
			t.Fatalf("the switch ended with %+v", problem)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the switch kept waiting after the store closed")
	}
	if slices.Contains(r.runtimes.calls, "stop a") {
		t.Fatalf("the switch went on past its drain: %v", r.runtimes.calls)
	}
}

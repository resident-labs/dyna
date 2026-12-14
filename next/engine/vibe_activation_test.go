package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/approve"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

func newVibeGateRig(t *testing.T) (*gateRig, contract.AccountID, contract.AccountID) {
	t.Helper()
	r := newGateRig(t, gateProfiles)
	svc := r.actions.service
	svc.SetLayout(box.Layout{Data: t.TempDir(), HostData: t.TempDir()})
	if err := svc.ConfigureOperations(r.ctx, map[contract.OpKind]approve.Entry{"accounts.action": r.actions.Entry()}, time.Minute); err != nil {
		t.Fatal(err)
	}
	r.actions.SetProviderRuntimes(r.runtimes, contract.HarnessPig, contract.HarnessAgy, contract.HarnessVibe)
	add := func(label string) contract.AccountID {
		id, err := store.NewVibeAccountID()
		if err != nil {
			t.Fatal(err)
		}
		if err := r.st.AddVibeAccount(r.ctx, id, label, time.Now()); err != nil {
			t.Fatal(err)
		}
		dir := svc.layout.HostVibeToken(string(id))
		writeFile(t, filepath.Join(dir, ".env"), "MISTRAL_API_KEY=FAKE_SENTINEL")
		writeFile(t, filepath.Join(dir, "auth_mechanism.json"), `{"version":1,"mechanism":"api_key"}`)
		return id
	}
	return r, add("one"), add("two")
}

func TestVibeOnlyExplicitIsolatedActivation(t *testing.T) {
	r, id, other := newVibeGateRig(t)
	s := r.actions.service
	target := admitTarget{Harness: contract.HarnessVibe, Model: contract.ModelChoice{Provider: contract.ModelProviderMistral, ID: "claude-opus"}}
	// Even a same-named model in a proxy credential is not a fallback.
	admit := func() store.Admission {
		t.Helper()
		a, err := r.actions.admitModel(r.ctx, r.sessions["s1"], target)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	if a := admit(); a.Hold == "" || a.Activation.Account != "" || s.vibeAvailable(r.ctx) {
		t.Fatal(a)
	}
	req := contract.AccountsActivateRequest{Account: id, Confirm: true}
	if _, p := r.actions.AccountsActivate(r.ctx, boxCaller("s1"), req); p == nil || p.Code != contract.ErrForbidden {
		t.Fatal(p)
	}
	req.WhenIdle = true
	if _, p := r.actions.AccountsActivate(r.ctx, owner, req); p == nil {
		t.Fatal("accepted PiG idle activation")
	}
	if out, p := r.actions.AccountsActivate(r.ctx, owner, contract.AccountsActivateRequest{Account: id}); p != nil || out.Provider != contract.ProviderVibe || len(r.runtimes.calls) != 0 {
		t.Fatal(out, p)
	}
	r.runtimes.probe = func(string) {
		if a := admit(); a.Hold == "" || a.Activation.Account != "" {
			t.Errorf("admitted during switch: %+v", a)
		}
		if _, p := r.actions.AccountsRemove(r.ctx, owner, contract.AccountsRemoveRequest{AccountID: id}); p == nil || p.Code != contract.ErrConflict {
			t.Errorf("removed active sign-in: %v", p)
		}
	}
	if out, p := r.activate(id); p != nil || out.Activation == nil || out.Activation.State != contract.ProviderActive {
		t.Fatal(out, p)
	}
	first := admit().Activation
	if !s.vibeAvailable(r.ctx) || first.Provider != contract.ProviderVibe || first.Account != id || first.Generation == 0 {
		t.Fatal(first)
	}
	if _, exists, err := r.st.AgyCutover(r.ctx); err != nil || exists {
		t.Fatal("Vibe wrote AGY inventory", err)
	}
	if _, err := r.st.AccountProxyID(r.ctx, id); err == nil {
		t.Fatal("Vibe acquired a proxy credential")
	}
	w := httptest.NewRecorder()
	r.actions.ConversationModel(nil, private.Conversation{Activation: first, Model: target.Model}, private.Pin{}).ServeHTTP(w, httptest.NewRequest("POST", "/", nil))
	if w.Code != http.StatusNotFound {
		t.Fatal(w.Code)
	}
	listed, p := r.actions.AccountsList(r.ctx, owner, contract.AccountsListRequest{})
	if p != nil {
		t.Fatal(p)
	}
	raw, _ := json.Marshal(listed)
	if strings.Contains(string(raw), "FAKE_SENTINEL") || !slices.ContainsFunc(listed.Accounts, func(a contract.Account) bool {
		return a.ID == id && a.Provider == contract.ProviderVibe && a.Active && a.State == contract.AccountConnected && len(a.Models) == 0
	}) {
		t.Fatal("wrong account listing")
	}
	if err := r.st.SetSessionAccountPin(r.ctx, "s1", other); err != nil {
		t.Fatal(err)
	}
	if a := admit(); a.Hold != contract.ProviderHoldPinConflict {
		t.Fatal(a)
	}
	if _, p := r.activate(other); p != nil {
		t.Fatal(p)
	}
	current := admit().Activation
	if current.Account != other || current.Generation <= first.Generation || !slices.Equal(r.runtimes.calls, []string{"start " + string(id), "stop " + string(id), "start " + string(other)}) {
		t.Fatal(current, r.runtimes.calls)
	}
	if ok, err := r.st.ActivationServes(r.ctx, first); err != nil || ok {
		t.Fatal(ok, err)
	}
	if _, p := r.actions.AccountsRemove(r.ctx, owner, contract.AccountsRemoveRequest{AccountID: id}); p != nil {
		t.Fatal(p)
	}
	if _, err := os.Stat(s.layout.HostVibeToken(string(id))); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if !s.vibeSignedIn(other) {
		t.Fatal("removed the wrong sign-in")
	}
	// ACP admission remains independent of proxy catalog refreshes.
	r.actions.credentials = func(context.Context) ([]model.Credential, error) { t.Fatal("proxy queried"); return nil, nil }
	if got := admit(); got.Activation != current {
		t.Fatal(got)
	}
}

func TestVibeMissingSignInOrHeldRuntimeNeverFallsBack(t *testing.T) {
	r, id, other := newVibeGateRig(t)
	dir := r.actions.service.layout.HostVibeToken(string(id))
	if err := os.Remove(filepath.Join(dir, ".env")); err != nil {
		t.Fatal(err)
	}
	if _, p := r.activate(id); p == nil || len(r.runtimes.calls) != 0 {
		t.Fatal(p)
	}
	r.runtimes.failStart = true
	if out, p := r.activate(other); p == nil || out.Activation == nil || out.Activation.State != contract.ProviderHeld {
		t.Fatal(out, p)
	}
	if r.actions.service.vibeAvailable(r.ctx) {
		t.Fatal("failed activation serves")
	}
	r.runtimes.failStart = false
	if _, p := r.activate(other); p != nil {
		t.Fatal(p)
	}
	sqlExec(t, r.st, "UPDATE provider_activations SET live_generation=live_generation+1 WHERE provider='vibe'")
	if r.actions.service.vibeAvailable(r.ctx) {
		t.Fatal("mismatched runtime serves")
	}
}

package engine

import (
	"context"
	"errors"
	"slices"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

// AccountsRefresh replaces only an idle, published PiG or Vibe runtime. Unlike
// activation, this cannot bootstrap a provider, recover a hold or force a drain.
func (a *AccountActions) AccountsRefresh(ctx context.Context, caller contract.Principal, req contract.AccountsRefreshRequest) (contract.AccountsRefreshResponse, *contract.Error) {
	var out contract.AccountsRefreshResponse
	if caller.Kind != contract.PrincipalOwner {
		return out, forbidden()
	}
	if req.Account == "" || req.Confirm && req.Generation <= 0 || !req.Confirm && req.Generation != 0 {
		return out, invalid("preview with the account ID alone; confirmation requires its published generation")
	}
	engine := a.service.runtime.ctx
	if engine == nil || engine.Err() != nil || a.runtimes == nil {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "runtime maintenance is unavailable or the engine is stopping"}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(engine, cancel)()
	if !a.switchMu.TryLock() {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "another account switch is running"}
	}
	defer a.switchMu.Unlock()
	target, problem := a.refreshTarget(ctx, req.Account)
	if problem != nil {
		return out, problem
	}
	before, attempt, err := a.beginRefresh(ctx, target, req.Generation)
	if err != nil {
		if errors.Is(err, store.ErrRefreshBusy) || errors.Is(err, store.ErrRefreshStale) {
			return out, &contract.Error{Code: contract.ErrConflict, Message: err.Error()}
		}
		return out, failure(err)
	}
	out = contract.AccountsRefreshResponse{Account: before.Account, Generation: before.Generation}
	if !req.Confirm {
		return out, nil
	}
	// Once committed, finish the switch or leave a durable hold even if
	// the owner disconnects. The old generation requires its launch receipt.
	row, problem := a.runSwitch(context.WithoutCancel(ctx), before, attempt, nil, switchRefresh)
	if problem == nil {
		out.Generation = row.Generation
	}
	return out, problem
}

// Vibe has its own private sign-in and never asks the model proxy for credentials.
func (a *AccountActions) refreshTarget(ctx context.Context, id contract.AccountID) (private.AccountBinding, *contract.Error) {
	var out private.AccountBinding
	vibe, err := a.service.store.VibeAccountExists(ctx, id)
	if err != nil {
		return out, failure(err)
	}
	harness := contract.HarnessPig
	if vibe {
		harness = contract.HarnessVibe
	}
	if !slices.Contains(a.activationHarnesses, harness) {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "runtime maintenance is unavailable for this harness"}
	}
	if vibe {
		if !a.service.vibeSignedIn(id) {
			return out, &contract.Error{Code: contract.ErrConflict, Message: "Vibe sign-in missing or not private"}
		}
		return private.AccountBinding{Account: contract.Account{ID: id, Provider: contract.ProviderVibe}}, nil
	}
	bindings, err := a.service.store.Accounts(ctx)
	if err != nil {
		return out, failure(err)
	}
	i := slices.IndexFunc(bindings, func(b private.AccountBinding) bool { return b.Account.ID == id })
	if i < 0 {
		return out, &contract.Error{Code: contract.ErrNotFound, Message: "account not found"}
	}
	target := bindings[i]
	provider := target.Account.Provider
	if provider == contract.ProviderAgy || provider == contract.ProviderVibe || provider == contract.ProviderAntigravity || !model.KnownProvider(provider) {
		return out, invalid("refresh is only for active PiG or Vibe providers")
	}
	credentials, err := a.credentials(ctx)
	if err != nil {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable"}
	}
	if !slices.ContainsFunc(credentials, func(c model.Credential) bool { return c.ID == target.ProxyID && a.signedIn(c) }) {
		return out, &contract.Error{Code: contract.ErrConflict, Message: errAccountSignedOut.Error()}
	}
	return target, nil
}

// A model grant registers before its final activation check. Holding the
// registry through commit makes earlier grants visible and later ones stale.
func (a *AccountActions) beginRefresh(ctx context.Context, target private.AccountBinding, generation int64) (store.ProviderActivation, private.Activation, error) {
	if !a.removeMu.TryLock() {
		return store.ProviderActivation{}, private.Activation{}, store.ErrRefreshBusy
	}
	defer a.removeMu.Unlock()
	a.flights.mu.Lock()
	defer a.flights.mu.Unlock()
	if len(a.flights.running[target.Account.Provider]) != 0 {
		return store.ProviderActivation{}, private.Activation{}, store.ErrRefreshBusy
	}
	if err := a.service.runtime.ctx.Err(); err != nil {
		return store.ProviderActivation{}, private.Activation{}, err
	}
	return a.service.store.BeginProviderRefresh(ctx, target, generation, a.service.now())
}

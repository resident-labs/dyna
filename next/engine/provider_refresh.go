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

// AccountsRefresh replaces only an idle, published PiG runtime. Unlike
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
	if engine == nil || engine.Err() != nil || a.runtimes == nil || !slices.Contains(a.activationHarnesses, contract.HarnessPig) {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "PiG runtime maintenance is unavailable or the engine is stopping"}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(engine, cancel)()
	if !a.switchMu.TryLock() {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "another account switch is running"}
	}
	defer a.switchMu.Unlock()
	bindings, err := a.service.store.Accounts(ctx)
	if err != nil {
		return out, failure(err)
	}
	i := slices.IndexFunc(bindings, func(b private.AccountBinding) bool { return b.Account.ID == req.Account })
	if i < 0 {
		return out, &contract.Error{Code: contract.ErrNotFound, Message: "PiG account not found"}
	}
	target := bindings[i]
	provider := target.Account.Provider
	if provider == contract.ProviderAgy || provider == contract.ProviderVibe || provider == contract.ProviderAntigravity || !model.KnownProvider(provider) {
		return out, invalid("refresh is only for active PiG providers")
	}
	credentials, err := a.credentials(ctx)
	if err != nil {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable"}
	}
	if !slices.ContainsFunc(credentials, func(c model.Credential) bool { return c.ID == target.ProxyID && a.signedIn(c) }) {
		return out, &contract.Error{Code: contract.ErrConflict, Message: errAccountSignedOut.Error()}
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
	row, problem := a.runSwitch(context.WithoutCancel(ctx), before, attempt, nil, true)
	if problem == nil {
		out.Generation = row.Generation
	}
	return out, problem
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

package engine

import (
	"context"
	"errors"
	"log"
	"slices"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

// AccountsRefresh replaces only an idle, published provider runtime. Unlike
// activation, this cannot bootstrap a provider or force a drain. Only explicit
// recreation can abandon a held refresh of this exact generation.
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
	if target.Account.Provider == contract.ProviderAgy {
		end, ok := a.service.AgyExclusive()
		if !ok {
			return out, &contract.Error{Code: contract.ErrConflict, Message: errAgyBusy.Error()}
		}
		defer end()
	}
	if target.Account.Provider == contract.ProviderAgy || target.Account.Provider == contract.ProviderVibe {
		if !a.acpSignedIn(target.Account) {
			return out, &contract.Error{Code: contract.ErrConflict, Message: "provider sign-in missing or invalid"}
		}
	}
	var plan *store.RefreshPlan
	if !req.Recreate {
		// Never inspect the host while holding the writer or the flight lock.
		// Confirmation repeats this snapshot including the latest dispatch
		// on each worker, in the same transaction that closes the route.
		plan = new(store.RefreshPlan)
		before, _, err := a.beginRefresh(ctx, target, 0, plan)
		if err != nil {
			return out, refreshProblem(err)
		}
		if req.Confirm && before.Generation != req.Generation {
			return out, refreshProblem(store.ErrRefreshStale)
		}
		plan.Present, err = a.runtimes.CheckRefresh(ctx, before.Activation, plan.Workers)
		if err != nil {
			return out, &contract.Error{Code: contract.ErrConflict, Message: "cannot verify the runtime for refresh: " + err.Error()}
		}
		out.Unavailable = len(plan.Workers) - len(plan.Present)
		if !req.Confirm {
			if err := a.service.store.CheckRefreshOffsets(ctx, plan); err != nil {
				return out, refreshProblem(err)
			}
			out.Account, out.Generation = before.Account, before.Generation
			return out, nil
		}
	}
	before, attempt, err := a.beginRefresh(ctx, target, req.Generation, plan)
	if err != nil {
		return out, refreshProblem(err)
	}
	out.Account, out.Generation = before.Account, before.Generation
	if !req.Confirm {
		return out, nil
	}
	// Once committed, finish even if the owner disconnects.
	row, problem := a.runSwitch(context.WithoutCancel(ctx), before, attempt, nil, switchRefresh)
	if problem == nil {
		out.Generation = row.Generation
	}
	return out, problem
}

func refreshProblem(err error) *contract.Error {
	if errors.Is(err, store.ErrRefreshBusy) || errors.Is(err, store.ErrRefreshStale) || errors.Is(err, store.ErrRefreshTruncated) {
		return &contract.Error{Code: contract.ErrConflict, Message: err.Error()}
	}
	return failure(err)
}

// A crash after publication can leave an empty or partially retired source.
// Retry at startup and after later switches. Never roll back a live successor.
func (a *AccountActions) cleanRefreshes(ctx context.Context) {
	sources, err := a.service.store.FinishedRefreshes(ctx)
	if err != nil {
		log.Printf("read provider refresh cleanup: %v", err)
		return
	}
	if len(sources) != 0 {
		// Owners may have cleared or closed while retirement was deferred.
		a.service.reapWorkers()
	}
	for _, source := range sources {
		err := a.runtimes.FinishRefresh(ctx, source)
		if err == nil {
			err = a.service.store.ForgetRefresh(ctx, source)
		}
		if err != nil {
			log.Printf("provider %s: retiring refresh source %d: %v", source.Provider, source.Generation, err)
		}
	}
}

// Isolated ACP runtimes never ask the model proxy for credentials.
func (a *AccountActions) refreshTarget(ctx context.Context, id contract.AccountID) (private.AccountBinding, *contract.Error) {
	var out private.AccountBinding
	harness := contract.HarnessPig
	if agy, err := a.service.store.AgyAccountExists(ctx, id); err != nil {
		return out, failure(err)
	} else if agy {
		harness = contract.HarnessAgy
	} else if vibe, err := a.service.store.VibeAccountExists(ctx, id); err != nil {
		return out, failure(err)
	} else if vibe {
		harness = contract.HarnessVibe
	}
	if !slices.Contains(a.activationHarnesses, harness) {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "runtime maintenance is unavailable for this harness"}
	}
	if provider := acpProvider(harness); provider != "" {
		return private.AccountBinding{Account: contract.Account{ID: id, Provider: provider}}, nil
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
		return out, invalid("account does not support provider runtime maintenance")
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
func (a *AccountActions) beginRefresh(ctx context.Context, target private.AccountBinding, generation int64, plan *store.RefreshPlan) (store.ProviderActivation, private.Activation, error) {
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
	return a.service.store.BeginProviderRefresh(ctx, target, generation, plan, a.service.now())
}

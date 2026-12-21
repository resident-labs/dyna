package engine

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

var errLegacyRoutesChanged = errors.New("the account or model routes changed; preview again")

// The wait belongs to this owner request, not the durable switch. No lock,
// account reservation or activation survives between attempts.
func (a *AccountActions) activateWhenIdle(ctx context.Context, req contract.AccountsActivateRequest) (out contract.AccountsActivateResponse, problem *contract.Error) {
	wait, every := a.switchWait, a.switchPoll
	if wait == 0 {
		wait = 5 * time.Minute
	}
	if every == 0 {
		every = time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if engine := a.service.runtime.ctx; engine != nil {
		defer context.AfterFunc(engine, cancel)()
	}
	begun := false
	defer func() {
		if !begun && problem != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				problem = &contract.Error{Code: contract.ErrConflict, Message: "idle wait timed out"}
			}
			problem.Message = "activation not started: " + problem.Message
		}
	}()
	target, out, problem := a.pigPreflight(ctx, req)
	if problem != nil {
		return out, problem
	}
	provider := target.Account.Provider
	st := a.service.store
	snapshot, err := st.ProviderActivations(ctx)
	if err != nil {
		return out, failure(err)
	}
	if _, ok := snapshot.Providers[provider]; ok {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "--when-idle is only for a provider's first PiG activation"}
	}
	catalog, err := a.catalog(ctx)
	if err != nil {
		return out, failure(err)
	}
	routes := catalog.legacyRoutes(provider)
	routes.ExpectedProxyID = target.ProxyID
	release := st.DeferLegacyDispatch(routes)
	if release == nil {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "another idle wait is running or the engine is stopping"}
	}
	// Even a failed start can leave a shared model on a different, legacy
	// provider. Publish wakes on success, but a durable hold does not.
	defer func() {
		if !begun {
			release()
		}
		a.wakeAfterIdle(ctx)
	}()
	for {
		if err := a.waitForLegacy(ctx, provider, routes, every); err != nil {
			return out, failure(err)
		}
		fresh, preview, p := a.pigPreflight(ctx, req)
		if p != nil {
			return preview, p
		}
		if fresh.Account.Provider != provider || fresh.ProxyID != target.ProxyID {
			return out, &contract.Error{Code: contract.ErrConflict, Message: errLegacyRoutesChanged.Error()}
		}
		if !a.switchMu.TryLock() {
			return out, &contract.Error{Code: contract.ErrConflict, Message: "another account switch is running"}
		}
		before, attempt, err := a.beginSwitch(ctx, fresh.Account, true, &routes)
		if err == nil {
			defer a.switchMu.Unlock()
			begun = true
			release()
			return a.finishSwitch(context.WithoutCancel(ctx), preview, before, attempt)
		}
		a.switchMu.Unlock()
		if errors.Is(err, store.ErrSwitchUnderWay) || errors.Is(err, errLegacyRoutesChanged) {
			return out, &contract.Error{Code: contract.ErrConflict, Message: "the provider or model routes changed; preview again"}
		}
		if !errors.Is(err, store.ErrLegacyWork) {
			return out, failure(err)
		}
	}
}

// Only a hint: a new request, agent or workflow can race the read. The
// normal first-activation fence repeats every check at commit.
func (a *AccountActions) waitForLegacy(ctx context.Context, provider contract.AccountProvider, routes store.LegacyRoutes, every time.Duration) error {
	for {
		if a.flights.count(provider) == 0 {
			unlock := a.bindLegacyProfiles(&routes)
			err := a.service.store.CheckLegacyWork(ctx, routes)
			unlock()
			if !errors.Is(err, store.ErrLegacyWork) {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.service.store.Done():
			return errors.New("the engine stopped")
		case <-time.After(every):
		}
	}
}

func (a *AccountActions) wakeAfterIdle(ctx context.Context) {
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if err := a.service.store.WakeWaitingSessions(cleanup); err != nil {
		log.Printf("wake sessions after idle wait: %v", err)
	}
}

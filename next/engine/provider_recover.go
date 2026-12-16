package engine

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/store"
)

// RecoverProviderSwitches closes orphaned exits before admitting work. A
// crash between route closure and Revoke can leave a live tunnel even for
// a held account that will never have another worker attached.
func (a *AccountActions) RecoverProviderSwitches(ctx context.Context) ([]private.Activation, error) {
	st := a.service.store
	replacements, err := st.RecoverProviderSwitches(ctx, a.service.now())
	if err != nil {
		return nil, err
	}
	snapshot, err := st.ProviderActivations(ctx)
	if err != nil {
		return nil, err
	}
	for _, row := range snapshot.Providers {
		if row.Live.Account != "" && !row.Serving() {
			if err := a.runtimes.Revoke(row.Live); err != nil {
				return nil, err
			}
		}
	}
	a.cleanRefreshes(ctx)
	return replacements, nil
}

const healCooldown = 15 * time.Second

type runtimeRecovery struct {
	generation int64
	cancel     context.CancelFunc
}

// One worker per lost activation owns retries, including when no further input
// arrives. Generation numbers are never reused, so a late report cannot cancel
// recovery of a newer generation. BeginLostRuntimeSwitch fences each attempt.
func (a *AccountActions) RecoverLostRuntime(lost private.Activation) {
	if a == nil || a.runtimes == nil || lost.Account == "" || lost.Generation <= 0 {
		return
	}
	engine := a.service.runtime.ctx
	if engine == nil || engine.Err() != nil {
		return
	}
	a.healMu.Lock()
	defer a.healMu.Unlock()
	if a.healing == nil {
		a.healing = make(map[contract.AccountProvider]*runtimeRecovery)
	}
	if current := a.healing[lost.Provider]; current != nil {
		if current.generation >= lost.Generation {
			return
		}
		current.cancel()
	}
	ctx, cancel := context.WithCancel(engine)
	recovery := &runtimeRecovery{generation: lost.Generation, cancel: cancel}
	a.healing[lost.Provider] = recovery
	a.healWG.Go(func() {
		defer cancel()
		defer func() {
			a.healMu.Lock()
			if a.healing[lost.Provider] == recovery {
				delete(a.healing, lost.Provider)
			}
			a.healMu.Unlock()
		}()
		for a.recoverLostRuntime(ctx, lost) {
			// Never sleep under the account or switch locks.
			select {
			case <-ctx.Done():
				return
			case <-a.service.store.Done():
				return
			case <-time.After(healCooldown):
			}
		}
	})
}

// A manual switch or refresh can publish during a recovery cooldown.
func (a *AccountActions) cancelSupersededRecovery(published private.Activation) {
	a.healMu.Lock()
	defer a.healMu.Unlock()
	if current := a.healing[published.Provider]; current != nil && current.generation < published.Generation {
		current.cancel()
	}
}

// recoverLostRuntime returns true when a transient failure or lock contention
// should be cooled down before another recovery attempt.
func (a *AccountActions) recoverLostRuntime(ctx context.Context, lost private.Activation) bool {
	if !a.switchMu.TryLock() {
		return true
	}
	defer a.switchMu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	if lost.Provider == contract.ProviderAgy {
		end, ok := a.service.AgyExclusive()
		if !ok {
			log.Printf("provider %s: deferring recovery of generation %d: Antigravity account operation in progress", lost.Provider, lost.Generation)
			return true
		}
		defer end()
	}
	if !a.removeMu.TryLock() {
		return true
	}
	exists, err := a.accountExists(ctx, lost.Provider, lost.Account)
	var before store.ProviderActivation
	var attempt private.Activation
	if err == nil && exists {
		before, attempt, err = a.service.store.BeginLostRuntimeSwitch(ctx, lost, a.service.now())
	}
	a.removeMu.Unlock()
	if err != nil {
		if errors.Is(err, store.ErrAdmissionStale) || ctx.Err() != nil {
			return false
		}
		log.Printf("provider %s: begin recovery of lost generation %d: %v", lost.Provider, lost.Generation, err)
		return true
	}
	if !exists {
		return false
	}
	log.Printf("provider %s: runtime lost on generation %d, starting generation %d", lost.Provider, lost.Generation, attempt.Generation)
	if row, problem := a.runSwitch(context.WithoutCancel(ctx), before, attempt, nil, switchRecover); problem != nil {
		log.Printf("provider %s: recovery of generation %d failed: %s", lost.Provider, lost.Generation, problem.Message)
		return row.State != contract.ProviderHeld
	}
	return false
}

func (a *AccountActions) accountExists(ctx context.Context, provider contract.AccountProvider, account contract.AccountID) (bool, error) {
	switch provider {
	case contract.ProviderAgy:
		return a.service.store.AgyAccountExists(ctx, account)
	case contract.ProviderVibe:
		return a.service.store.VibeAccountExists(ctx, account)
	default:
		_, err := a.service.store.AccountProxyID(ctx, account)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	}
}

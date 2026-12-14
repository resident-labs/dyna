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

const defaultHealCooldown = 15 * time.Second

// RecoverLostRuntime restarts a published provider whose runtime container was
// found stopped or missing (for example after a host reboot). Concurrent calls
// for the same provider coalesce into one in-flight recovery, and transient
// failures or contention back off with a cooldown rather than burning the
// generation or holding the provider.
func (a *AccountActions) RecoverLostRuntime(lost private.Activation) {
	if a == nil || a.runtimes == nil || lost.Account == "" || lost.Generation <= 0 {
		return
	}
	engineCtx := a.service.runtime.ctx
	if engineCtx == nil || engineCtx.Err() != nil {
		return
	}
	now := a.service.now()
	a.healMu.Lock()
	if a.healing == nil {
		a.healing = make(map[contract.AccountProvider]bool)
	}
	if a.healing[lost.Provider] || now.Before(a.healAfter[lost.Provider]) {
		a.healMu.Unlock()
		return
	}
	a.healing[lost.Provider] = true
	a.healMu.Unlock()
	a.healWG.Add(1)
	go func() {
		var retryAfter bool
		defer func() {
			a.healMu.Lock()
			delete(a.healing, lost.Provider)
			if retryAfter {
				cooldown := a.healCooldown
				if cooldown == 0 {
					cooldown = defaultHealCooldown
				}
				if a.healAfter == nil {
					a.healAfter = make(map[contract.AccountProvider]time.Time)
				}
				a.healAfter[lost.Provider] = a.service.now().Add(cooldown)
			} else {
				delete(a.healAfter, lost.Provider)
			}
			a.healMu.Unlock()
			a.healWG.Done()
		}()
		retryAfter = a.recoverLostRuntime(engineCtx, lost)
	}()
}

// recoverLostRuntime returns true when a transient failure or lock contention
// should be cooled down before another recovery attempt.
func (a *AccountActions) recoverLostRuntime(ctx context.Context, lost private.Activation) bool {
	a.switchMu.Lock()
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
	a.removeMu.Lock()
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
	if _, problem := a.runSwitch(context.WithoutCancel(ctx), before, attempt, nil, switchRecover); problem != nil {
		log.Printf("provider %s: recovery of generation %d failed: %s", lost.Provider, lost.Generation, problem.Message)
		return true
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

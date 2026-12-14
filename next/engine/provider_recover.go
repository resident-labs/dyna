package engine

import (
	"context"
	"errors"
	"log"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/store"
)

// RecoverLostRuntime restarts a published provider whose runtime container was
// found stopped or missing (for example after a host reboot). It runs the same
// verified stop, fresh generation and publish sequence as an account switch,
// keeping the same account, at most once per generation.
func (a *AccountActions) RecoverLostRuntime(lost private.Activation) {
	if a == nil || a.runtimes == nil || lost.Account == "" || lost.Generation <= 0 {
		return
	}
	engineCtx := a.service.runtime.ctx
	if engineCtx == nil || engineCtx.Err() != nil {
		return
	}
	a.healMu.Lock()
	if a.healed == nil {
		a.healed = make(map[contract.AccountProvider]int64)
	}
	if a.healed[lost.Provider] >= lost.Generation {
		a.healMu.Unlock()
		return
	}
	a.healed[lost.Provider] = lost.Generation
	a.healMu.Unlock()
	a.healWG.Add(1)
	go func() {
		defer a.healWG.Done()
		a.recoverLostRuntime(engineCtx, lost)
	}()
}

func (a *AccountActions) recoverLostRuntime(ctx context.Context, lost private.Activation) {
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	if lost.Provider == contract.ProviderAgy {
		end, ok := a.service.AgyExclusive()
		if !ok {
			log.Printf("provider %s: skip recovery of generation %d: Antigravity account operation in progress", lost.Provider, lost.Generation)
			return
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
		if !errors.Is(err, store.ErrAdmissionStale) && ctx.Err() == nil {
			log.Printf("provider %s: begin recovery of lost generation %d: %v", lost.Provider, lost.Generation, err)
		}
		return
	}
	if !exists {
		return
	}
	log.Printf("provider %s: runtime lost on generation %d, starting generation %d", lost.Provider, lost.Generation, attempt.Generation)
	if _, problem := a.runSwitch(context.WithoutCancel(ctx), before, attempt, nil, switchRecover); problem != nil {
		log.Printf("provider %s: recovery of generation %d failed: %s", lost.Provider, lost.Generation, problem.Message)
	}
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

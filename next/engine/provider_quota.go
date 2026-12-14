package engine

import (
	"context"
	"errors"
	"log"
	"slices"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

// RunQuotaTransfers observes only the local proxy's credential state. Never
// call the usage readers or infer a denial from a meter, HTTP status, turn
// error or retry delay. A check cannot race another check on the same engine.
func (a *AccountActions) RunQuotaTransfers(ctx context.Context) {
	ticks := time.NewTicker(10 * time.Second)
	defer ticks.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks.C:
			if err := a.checkQuota(ctx); err != nil && ctx.Err() == nil {
				log.Printf("provider quota transfer: %v", err)
			}
		}
	}
}

func (a *AccountActions) checkQuota(ctx context.Context) error {
	if a.runtimes == nil || !slices.Contains(a.activationHarnesses, contract.HarnessPig) {
		return nil
	}
	snapshot, err := a.service.store.ProviderActivations(ctx)
	if err != nil {
		return err
	}
	var live []private.Activation
	for _, p := range []contract.AccountProvider{contract.ProviderOpenAI, contract.ProviderAnthropic} {
		if row := snapshot.Providers[p]; row.State == contract.ProviderActive {
			live = append(live, row.Activation)
		}
	}
	if len(live) == 0 {
		return nil
	}
	credentials, err := a.credentials(ctx)
	if err != nil {
		return err
	}
	for _, c := range credentials {
		if c.PauseReason != "quota_reached" {
			continue
		}
		old, err := a.service.store.AccountOfProxyID(ctx, c.ID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		for _, current := range live {
			if current.Provider == old.Provider && current.Account == old.ID {
				if err := a.transferQuota(ctx, current); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Join the normal switch only while the exhausted activation is still
// serving. A held runtime, a manual change and a cleared denial win.
func (a *AccountActions) transferQuota(ctx context.Context, current private.Activation) error {
	if !a.switchMu.TryLock() {
		return nil
	}
	defer a.switchMu.Unlock()
	// AccountsResume and removal take removeMu too. Never keep that lock
	// across the drain: the owner can clear the old limit while it finishes.
	a.removeMu.Lock()
	target, preview, err := a.quotaTarget(ctx, current)
	if err != nil || target == "" {
		a.removeMu.Unlock()
		return err
	}
	before, attempt, err := a.service.store.BeginQuotaSwitch(ctx, current, target, a.service.now())
	a.removeMu.Unlock()
	if err != nil {
		return err
	}
	log.Printf("provider %s: quota exhausted on generation %d, transferring to generation %d", current.Provider, current.Generation, attempt.Generation)
	if _, problem := a.finishSwitch(context.WithoutCancel(ctx), preview, before, attempt); problem != nil {
		return errors.New(problem.Message)
	}
	return nil
}

func (a *AccountActions) quotaTarget(ctx context.Context, current private.Activation) (contract.AccountID, contract.AccountsActivateResponse, error) {
	var preview contract.AccountsActivateResponse
	bindings, err := a.service.store.Accounts(ctx)
	if err != nil {
		return "", preview, err
	}
	var source private.AccountBinding
	for _, b := range bindings {
		if b.Account.ID == current.Account {
			source = b
			break
		}
	}
	if source.ProxyID == "" {
		return "", preview, nil
	}
	// Preview once, on the existing account. A room that was already denied
	// need not be covered, nor a parent using a different provider from its agent.
	required := make(map[string]bool)
	preview, problem := a.previewActivation(ctx, source.Account, required)
	if problem != nil {
		return "", preview, errors.New(problem.Message)
	}
	routing, ok := a.quotas.Routing(ctx)
	if !ok {
		return "", preview, nil
	}
	files, err := a.credentials(ctx)
	if err != nil {
		return "", preview, err
	}
	byID := make(map[string]model.Credential, len(files))
	for _, c := range files {
		byID[c.ID] = c
	}
	exhausted := byID[source.ProxyID]
	if exhausted.PauseReason != "quota_reached" || len(exhausted.Models) == 0 || exhausted.LimitedUntil != nil && !exhausted.LimitedUntil.After(a.service.now()) {
		return "", preview, nil
	}
	var best int
	var target contract.AccountID
	for _, b := range bindings {
		if b.Account.Provider != current.Provider || b.Account.ID == current.Account {
			continue
		}
		file := byID[b.ProxyID]
		place := routing[file.Index]
		if place.Rank <= 0 || place.Spent || place.Gated || best != 0 && place.Rank >= best || file.PauseReason != "" || file.LimitedUntil != nil || !a.signedIn(file) {
			continue
		}
		if len(file.Models) == 0 || !coversQuotaTransfer(preview, required, b.Account, file) {
			continue
		}
		best, target = place.Rank, b.Account.ID
	}
	return target, preview, nil
}

// A provider serves all rooms together. Never relax a room limit or a pin.
func coversQuotaTransfer(preview contract.AccountsActivateResponse, required map[string]bool, target contract.Account, file model.Credential) bool {
	for id := range required {
		if !slices.Contains(file.Models, id) {
			return false
		}
	}
	for _, session := range preview.Sessions {
		if session.Hold != contract.ProviderHoldRoomDenied && len(target.Rooms) > 0 && !slices.Contains(target.Rooms, session.Room) {
			return false
		}
	}
	return true
}

package engine

import (
	"context"
	"errors"
	"log"
	"slices"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/agylogin"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

// RunQuotaTransfers checks serving generations for an account-wide
// denial. Neither a usage meter nor a generic request failure suffices.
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
	if a.runtimes == nil {
		return nil
	}
	snapshot, err := a.service.store.ProviderActivations(ctx)
	if err != nil {
		return err
	}
	var problems error
	for _, harness := range a.activationHarnesses {
		if provider := acpProvider(harness); provider != "" {
			if row := snapshot.Providers[provider]; row.Serving() {
				problems = errors.Join(problems, a.transferQuota(ctx, row.Activation))
			}
		}
	}
	if slices.Contains(a.activationHarnesses, contract.HarnessPig) {
		problems = errors.Join(problems, a.checkProxyQuota(ctx, snapshot))
	}
	return problems
}

func (a *AccountActions) checkProxyQuota(ctx context.Context, snapshot store.ProviderActivations) error {
	var live []private.Activation
	for provider, row := range snapshot.Providers {
		if row.Serving() && model.KnownProvider(provider) {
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
	var candidate contract.Account
	var preview contract.AccountsActivateResponse
	var err error
	var limit store.ACPLimit
	var checked time.Time
	acp := current.Provider == contract.ProviderAgy || current.Provider == contract.ProviderVibe
	if acp {
		checked = a.service.now()
		limits, err := a.service.store.ACPLimits(ctx, checked)
		if err != nil {
			return err
		}
		limit = limits[current.Account]
		if limit.Until.IsZero() {
			if waiting, ok := a.quotaPending[current.Provider]; ok {
				log.Printf("provider %s: quota wait ended on generation %d", current.Provider, waiting.generation)
				delete(a.quotaPending, current.Provider)
			}
			return nil
		}
		// Probe the official CLI without holding switch or removal locks.
		var reason string
		candidate, reason, err = a.acpQuotaTarget(ctx, current, limits, checked)
		if err != nil {
			return err
		}
		if candidate.ID == "" {
			if reason == "" {
				return nil
			}
			return a.pendingQuota(ctx, current, limit, checked, reason)
		}
		var problem *contract.Error
		preview, problem = a.activationPreview(ctx, candidate)
		if problem != nil {
			return a.pendingQuota(ctx, current, limit, checked, "activation preview unavailable")
		}
	}
	if !a.switchMu.TryLock() {
		if acp {
			return a.pendingQuota(ctx, current, limit, checked, "another switch in progress")
		}
		return nil
	}
	defer a.switchMu.Unlock()
	if current.Provider == contract.ProviderAgy {
		end, ok := a.service.AgyExclusive()
		if !ok {
			return a.pendingQuota(ctx, current, limit, checked, "account change in progress")
		}
		defer end()
	}
	// AccountsResume and removal take removeMu too. Never keep that lock
	// across the drain: the owner can clear the old limit while it finishes.
	a.removeMu.Lock()
	target := candidate.ID
	if acp {
		err = a.checkACPAccount(ctx, candidate)
		if err == nil && !a.acpSignedIn(candidate) {
			target = ""
		}
	} else {
		target, preview, err = a.quotaTarget(ctx, current)
	}
	if err != nil || target == "" {
		a.removeMu.Unlock()
		return err
	}
	before, attempt, err := a.service.store.BeginQuotaSwitch(ctx, current, target, limit.DeniedAt, a.service.now())
	a.removeMu.Unlock()
	if err != nil {
		return err
	}
	log.Printf("provider %s: quota exhausted on generation %d, transferring to generation %d", current.Provider, current.Generation, attempt.Generation)
	if _, problem := a.finishSwitch(context.WithoutCancel(ctx), preview, before, attempt); problem != nil {
		return errors.New(problem.Message)
	}
	log.Printf("provider %s: quota transfer complete, generation %d now serving", current.Provider, attempt.Generation)
	delete(a.quotaPending, current.Provider)
	return nil
}

const (
	fastQuotaWindow  = 2 * time.Minute
	agyRecoveryGrace = 5 * time.Minute
)

type quotaWait struct {
	generation int64
	deniedAt   time.Time
	reason     string
}

// Only the scan owns this diagnostic state. The notice itself is durable.
func (a *AccountActions) pendingQuota(ctx context.Context, current private.Activation, limit store.ACPLimit, checked time.Time, reason string) error {
	pending := quotaWait{current.Generation, limit.DeniedAt, reason}
	if a.quotaPending[current.Provider] != pending {
		log.Printf("provider %s: quota transfer pending on generation %d: %s", current.Provider, current.Generation, reason)
		if a.quotaPending == nil {
			a.quotaPending = make(map[contract.AccountProvider]quotaWait)
		}
		a.quotaPending[current.Provider] = pending
	}
	// A slow probe begun before the last fast check must not wake the room early.
	if limit.NoticePending && !checked.Before(limit.DeniedAt.Add(fastQuotaWindow)) {
		return a.service.store.NotifyACPLimit(ctx, current, limit.DeniedAt, a.service.now())
	}
	return nil
}

// Both ACP providers park work on an account reset. Vibe's comes
// directly from account.budget. Antigravity can also report model resets,
// so confirm an exhausted primary window before moving the account.
func (a *AccountActions) acpQuotaTarget(ctx context.Context, current private.Activation, limits map[contract.AccountID]store.ACPLimit, now time.Time) (contract.Account, string, error) {
	accounts, err := a.acpAccounts(ctx, current.Provider)
	if err != nil {
		return contract.Account{}, "", err
	}
	accounts = slices.DeleteFunc(accounts, func(b private.AccountBinding) bool {
		return b.Account.ID == current.Account || !limits[b.Account.ID].Until.IsZero() || !a.acpSignedIn(b.Account)
	})
	// Don't poll the provider when there's nowhere to switch.
	if len(accounts) == 0 {
		return contract.Account{}, "no eligible alternative", nil
	}
	if current.Provider == contract.ProviderVibe {
		return accounts[0].Account, "", nil
	}

	limit := limits[current.Account]
	// First check, then bounded rechecks as usage catches up. Skip missed
	// intervals. After that the normal five-minute cache applies again.
	since := limit.DeniedAt
	for _, after := range []time.Duration{10 * time.Second, 30 * time.Second, time.Minute, fastQuotaWindow} {
		if now.Sub(limit.DeniedAt) >= after {
			since = limit.DeniedAt.Add(after)
		}
	}
	canRecover := !now.Before(limit.LastDenial.Add(agyRecoveryGrace))
	if canRecover {
		since = limit.LastDenial.Add(agyRecoveryGrace)
	}
	spent, available := a.geminiQuota(ctx, current.Account, since)
	if !spent {
		if !available {
			return contract.Account{}, "source usage unavailable or inconclusive", nil
		}
		if !canRecover {
			return contract.Account{}, "source Gemini meter shows headroom", nil
		}
		return contract.Account{}, "", a.service.store.RecoverAgyLimit(ctx, current.Account, limit, a.service.now())
	}

	reason := "alternative Gemini quota exhausted"
	for _, binding := range accounts {
		spent, available := a.geminiQuota(ctx, binding.Account.ID, since)
		if available {
			return binding.Account, "", nil
		}
		if !spent {
			reason = "alternative usage unavailable or inconclusive"
		}
	}
	return contract.Account{}, reason, nil
}

func (a *AccountActions) geminiQuota(ctx context.Context, id contract.AccountID, since time.Time) (spent, available bool) {
	usage, ok, _ := a.agy.ReadUsageSince(ctx, id, since)
	if !ok || usage.Cause != contract.UsageOK {
		return false, false
	}
	return agylogin.GeminiQuota(usage.Windows, a.service.now())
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

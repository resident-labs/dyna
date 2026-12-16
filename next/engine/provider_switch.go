package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
)

// AccountsActivate is the owner's switch of a provider to one account for every room: `dyna accounts activate`. Without
// Confirm it changes nothing and lists the sessions the provider serves and what would hold each. With Confirm:
//
//  1. The provider admits no new work (Admit holds it); work already running on the old account goes on.
//  2. That work settles for up to a bound: the provider's model requests and the turns and agents of its sessions.
//  3. The provider serves nothing; requests still running on the old account are ended.
//  4. The old runtime is stopped and verified gone. The row records the one runtime that may run, and only it is ever stopped:
//     a held provider's is stopped first, while it stays held.
//  5. The new account's runtime is recorded, then started, from a generation no activation has had; it is never started twice.
//  6. Only then is the new activation published, and the sessions waiting with work are woken.
//
// A step that fails holds the provider, which then serves nothing, and says what failed; running the switch again finishes
// it. The steps are durable: an engine that stops mid-switch holds it too. Only the owner may request this operation.
// Confirmed quota outages use the same drain and replacement on an already active provider.
func (a *AccountActions) AccountsActivate(ctx context.Context, caller contract.Principal, req contract.AccountsActivateRequest) (contract.AccountsActivateResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalOwner {
		return contract.AccountsActivateResponse{}, forbidden()
	}
	if req.WhenIdle && !req.Confirm {
		return contract.AccountsActivateResponse{}, invalid("--when-idle requires --confirm; activation not started")
	}
	if agy, err := a.service.store.AgyAccountExists(ctx, req.Account); err != nil {
		if req.WhenIdle {
			return contract.AccountsActivateResponse{}, failure(fmt.Errorf("activation not started: %w", err))
		}
		return contract.AccountsActivateResponse{}, failure(err)
	} else if agy {
		if req.WhenIdle {
			return contract.AccountsActivateResponse{}, invalid("--when-idle is only for first PiG activation; activation not started")
		}
		return a.activateACP(ctx, req, contract.HarnessAgy)
	}
	if vibe, err := a.service.store.VibeAccountExists(ctx, req.Account); err != nil {
		return contract.AccountsActivateResponse{}, failure(err)
	} else if vibe {
		if req.WhenIdle {
			return contract.AccountsActivateResponse{}, invalid("--when-idle is only for first PiG activation; activation not started")
		}
		return a.activateACP(ctx, req, contract.HarnessVibe)
	}
	if req.WhenIdle {
		return a.activateWhenIdle(ctx, req)
	}
	target, out, problem := a.pigPreflight(ctx, req)
	if problem != nil || !req.Confirm {
		return out, problem
	}
	if !a.switchMu.TryLock() {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "another account switch is running; wait for it to end"}
	}
	defer a.switchMu.Unlock()
	return a.switchTo(ctx, out, target.Account)
}

func (a *AccountActions) pigPreflight(ctx context.Context, req contract.AccountsActivateRequest) (private.AccountBinding, contract.AccountsActivateResponse, *contract.Error) {
	// The owner sees the accounts' models as the proxy lists them now.
	if err := a.loadModels(ctx); err != nil {
		return private.AccountBinding{}, contract.AccountsActivateResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable"}
	}
	bindings, err := a.service.store.Accounts(ctx)
	if err != nil {
		return private.AccountBinding{}, contract.AccountsActivateResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable"}
	}
	index := slices.IndexFunc(bindings, func(b private.AccountBinding) bool { return b.Account.ID == req.Account })
	if index < 0 {
		return private.AccountBinding{}, contract.AccountsActivateResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "account not found"}
	}
	target := bindings[index]
	out, problem := a.activationPreview(ctx, target.Account)
	if problem != nil || !req.Confirm {
		return target, out, problem
	}
	if problem := a.packagesRefusal(ctx, out); problem != nil {
		return target, out, problem
	}
	if a.runtimes == nil || !slices.Contains(a.activationHarnesses, contract.HarnessPig) {
		return target, out, &contract.Error{Code: contract.ErrUnavailable, Message: "PiG activation is not available on this engine; nothing was changed"}
	}
	credentials, err := a.credentials(ctx)
	if err != nil {
		return target, out, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable"}
	}
	credential := slices.IndexFunc(credentials, func(c model.Credential) bool { return c.ID == target.ProxyID })
	if credential < 0 || !a.signedIn(credentials[credential]) {
		return target, out, &contract.Error{Code: contract.ErrConflict, Message: errAccountSignedOut.Error()}
	}
	if credentials[credential].PauseReason == "quota_reached" {
		return target, out, &contract.Error{Code: contract.ErrConflict, Message: "This account reached its quota. Clear its quota hold in Settings before switching to it."}
	}
	return target, out, nil
}

// Only an isolated runtime receives an ACP sign-in. Neither preview nor
// activation copies it into the proxy catalog or a compute workspace.
func (a *AccountActions) activateACP(ctx context.Context, req contract.AccountsActivateRequest, harness contract.Harness) (contract.AccountsActivateResponse, *contract.Error) {
	accounts, err := a.acpAccounts(ctx, acpProvider(harness))
	if err != nil {
		return contract.AccountsActivateResponse{}, failure(err)
	}
	i := slices.IndexFunc(accounts, func(b private.AccountBinding) bool { return b.Account.ID == req.Account })
	if i < 0 {
		return contract.AccountsActivateResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "account not found"}
	}
	target := accounts[i].Account
	out, problem := a.activationPreview(ctx, target)
	if problem != nil {
		return out, problem
	}
	if !req.Confirm {
		return out, nil
	}
	if problem := a.packagesRefusal(ctx, out); problem != nil {
		return out, problem
	}
	if a.runtimes == nil || !slices.Contains(a.activationHarnesses, harness) {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: fmt.Sprintf("%s activation is not available on this engine; nothing was changed", harness)}
	}
	// Serialize provider switches; beginSwitch rechecks the account under removeMu.
	if !a.switchMu.TryLock() {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "another account switch is running; wait for it to end; nothing was changed"}
	}
	defer a.switchMu.Unlock()
	if harness == contract.HarnessVibe {
		if !a.acpSignedIn(target) {
			return out, &contract.Error{Code: contract.ErrConflict, Message: "Vibe sign-in missing or not private; remove the account and import it again"}
		}
		return a.switchTo(ctx, out, target)
	}
	end, ok := a.service.AgyExclusive()
	if !ok {
		return out, &contract.Error{Code: contract.ErrConflict, Message: errAgyBusy.Error() + "; nothing was changed"}
	}
	defer end()
	if exists, err := a.service.store.AgyAccountExists(ctx, target.ID); err != nil {
		return out, failure(err)
	} else if !exists {
		return out, &contract.Error{Code: contract.ErrNotFound, Message: "account not found"}
	}
	if !a.acpSignedIn(target) {
		return out, &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("%s has no stored sign-in; remove it and add it again", target.Label)}
	}
	return a.switchTo(ctx, out, target)
}

func (a *AccountActions) acpSignedIn(target contract.Account) bool {
	if target.Provider == contract.ProviderVibe {
		return a.service.vibeSignedIn(target.ID)
	}
	info, err := os.Lstat(a.service.layout.HostAgyToken(string(target.ID)))
	return err == nil && info.Mode().IsRegular() && info.Size() != 0
}

// switchTo begins the confirmed switch to target and carries it to its end or its hold. The caller holds switchMu.
func (a *AccountActions) switchTo(ctx context.Context, out contract.AccountsActivateResponse, target contract.Account) (contract.AccountsActivateResponse, *contract.Error) {
	provider := target.Provider
	snapshot, err := a.service.store.ProviderActivations(ctx)
	if err != nil {
		return out, failure(err)
	}
	if row, ok := snapshot.Providers[provider]; ok && row.State == contract.ProviderActive && row.Account == target.ID {
		return out, &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("%s is the active account already", target.Label)}
	}
	// From here the switch runs to its end or its hold even if the caller goes away.
	ctx = context.WithoutCancel(ctx)
	// A held provider's runtime that may still run is stopped first, while the provider stays held and before anything is
	// drawn or replaced: it is the one runtime that may hold the provider's name.
	if row, ok := snapshot.Providers[provider]; ok && row.State == contract.ProviderHeld && row.Live.Account != "" {
		// A held refresh may still own moved HOMEs on this attempt. Journal
		// the owner's choice to retry or abandon before touching either tree.
		pending, err := a.service.store.RefreshPending(ctx, row.Activation)
		if err != nil {
			return out, failure(err)
		}
		if !pending {
			// Abandoning a refresh can itself be interrupted before removal.
			// A later activation still needs proof to stop a published source.
			stop := a.runtimes.Stop
			if row.Live == row.Activation {
				stop = a.runtimes.StopPublished
			}
			err = a.stopLive(ctx, row.Live, stop)
		}
		if err != nil {
			out.Activation = &contract.ProviderActivation{Provider: provider, Account: row.Account, State: row.State, Target: row.Attempt.Account, Detail: row.Detail}
			return out, &contract.Error{Code: contract.ErrUnavailable, Message: fmt.Sprintf("%v; the provider stays held and nothing was changed: run the switch again", err)}
		}
	}
	_, governed := snapshot.Providers[provider]
	before, attempt, err := a.beginSwitch(ctx, target, !governed && provider != contract.ProviderAgy && provider != contract.ProviderVibe, nil)
	if errors.Is(err, store.ErrLegacyWork) {
		return out, &contract.Error{Code: contract.ErrConflict, Message: err.Error() + "; nothing was changed"}
	}
	if errors.Is(err, store.ErrRuntimeLive) || errors.Is(err, store.ErrSwitchUnderWay) {
		return out, &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("%v: the provider changed meanwhile; run the switch again", err)}
	}
	if err != nil {
		return out, failure(err)
	}
	return a.finishSwitch(ctx, out, before, attempt)
}

type switchMode int

const (
	switchNormal switchMode = iota
	switchRefresh
	switchRecover
)

func (a *AccountActions) finishSwitch(ctx context.Context, out contract.AccountsActivateResponse, before store.ProviderActivation, attempt private.Activation) (contract.AccountsActivateResponse, *contract.Error) {
	sessions := make([]contract.SessionID, len(out.Sessions))
	for i, session := range out.Sessions {
		sessions[i] = session.Session
	}
	row, problem := a.runSwitch(ctx, before, attempt, sessions, switchNormal)
	out.Activation = &contract.ProviderActivation{Provider: attempt.Provider, Account: row.Account, State: row.State, Target: row.Attempt.Account, Detail: row.Detail}
	return out, problem
}

// activationPreview lists the open sessions the provider would serve with target active, the session's own conversation or
// the agents of its live workflows, with what would hold each, whether its current box is laid out for the legacy harness,
// where governed work never runs, and whether the session would be stranded: its conversations split between governed
// providers, which run only in compute-only boxes, and legacy ones, which never share a box with them. It also lists the
// provider's models that another provider serves too with no profile naming either.
func (a *AccountActions) activationPreview(ctx context.Context, target contract.Account) (contract.AccountsActivateResponse, *contract.Error) {
	return a.previewActivation(ctx, target, nil)
}

// When requested, collect the provider's models in use while resolving the
// preview. A session and its workflow agents can use different providers.
func (a *AccountActions) previewActivation(ctx context.Context, target contract.Account, required map[string]bool) (contract.AccountsActivateResponse, *contract.Error) {
	provider := target.Provider
	out := contract.AccountsActivateResponse{Provider: provider, Sessions: []contract.ActivationSession{}, Ambiguous: []string{}}
	catalog, err := a.catalog(ctx)
	if err != nil {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable"}
	}
	for id, serving := range catalog.serving {
		if len(serving) > 1 && slices.Contains(serving, provider) && !slices.Contains(serving, a.service.profiles.ModelProvider(id)) {
			out.Ambiguous = append(out.Ambiguous, id)
		}
	}
	slices.Sort(out.Ambiguous)
	snapshot, err := a.service.store.ProviderActivations(ctx)
	if err != nil {
		return out, failure(err)
	}
	// The providers as they would be once target is active.
	after := store.ProviderActivations{Providers: map[contract.AccountProvider]store.ProviderActivation{provider: {Activation: private.Activation{Provider: provider, Account: target.ID}, State: contract.ProviderActive}}}
	for other, row := range snapshot.Providers {
		if other != provider {
			after.Providers[other] = row
		}
	}
	sessions, err := a.service.store.UnclosedSessions(ctx)
	if err != nil {
		return out, failure(err)
	}
	legacyBoxes, err := a.service.store.LegacyBoxSessions(ctx)
	if err != nil {
		return out, failure(err)
	}
	for _, session := range sessions {
		pin, err := a.service.store.SessionAccountPin(ctx, session.ID)
		if err != nil {
			return out, failure(err)
		}
		workflows, err := a.service.store.LiveWorkflow2Profiles(ctx, session.ID)
		if err != nil {
			return out, failure(err)
		}
		entry := contract.ActivationSession{Session: session.ID, Room: session.Room, Name: session.Name, Profile: session.Profile}
		affected, governed, legacy := false, false, false
		for i, profile := range append([]contract.ProfileName{session.Profile}, workflows...) {
			choice, _, err := a.service.profiles.Model(profile)
			if err != nil {
				continue
			}
			harness := a.service.profiles.Harness(profile)
			r, err := a.resolve(ctx, func(context.Context) (accountCatalog, error) { return catalog, nil }, after, session.Room, pin, choice.ID, harness, a.namedProvider)
			if err != nil {
				return out, failure(err)
			}
			if r.hold == contract.ProviderHoldAmbiguous && !slices.Contains(out.Ambiguous, choice.ID) {
				continue
			}
			governed = governed || r.governed
			legacy = legacy || !r.governed && r.hold == ""
			if r.provider != provider && r.hold != contract.ProviderHoldAmbiguous {
				continue
			}
			affected = true
			if required != nil && r.provider == provider && r.hold != contract.ProviderHoldRoomDenied {
				required[choice.ID] = true
			}
			if entry.Hold == "" {
				entry.Hold = r.hold
			}
			if i > 0 {
				entry.Workflows = append(entry.Workflows, profile)
			}
			if entry.Hold == "" {
				entry.Hold, err = a.packageHold(session.Room, session.Root, harness, i > 0)
				if err != nil {
					return out, failure(err)
				}
			}
		}
		if affected {
			entry.Stranded = governed && legacy
			entry.LegacyBox = slices.Contains(legacyBoxes, session.ID)
			out.Sessions = append(out.Sessions, entry)
		}
	}
	return out, nil
}

// packagesRefusal refuses a provider's first activation while a PiG session it would serve has Pi packages, before anything
// is held: their extensions run only in the session's box, and the provider's conversations run elsewhere. The sessions
// keep their boxes and nothing changes. Once a provider is governed, admission holds such a session's work instead, so an
// account switch goes on.
func (a *AccountActions) packagesRefusal(ctx context.Context, out contract.AccountsActivateResponse) *contract.Error {
	snapshot, err := a.service.store.ProviderActivations(ctx)
	if err != nil {
		return failure(err)
	}
	if _, governed := snapshot.Providers[out.Provider]; governed {
		return nil
	}
	var held []string
	for _, session := range out.Sessions {
		if session.Hold == contract.ProviderHoldPiPackages {
			held = append(held, fmt.Sprintf("%s in %s", session.Name, session.Room))
		}
	}
	if len(held) == 0 {
		return nil
	}
	return &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("these sessions use Pi packages whose extensions cannot run on a provider: %s; use dyna package list to find them, then disable or remove them; nothing was changed", strings.Join(held, ", "))}
}

func (catalog accountCatalog) legacyRoutes(provider contract.AccountProvider) store.LegacyRoutes {
	routes := store.LegacyRoutes{Models: make(map[string]bool, len(catalog.serving))}
	for id, providers := range catalog.serving {
		// Legacy grants can include any provider listing a model, even with a profile pin.
		routes.Models[id] = slices.Contains(providers, provider)
	}
	return routes
}

func (a *AccountActions) bindLegacyProfiles(routes *store.LegacyRoutes) func() {
	view, _, release := a.service.readProfiles()
	routes.ProfileAffected = func(name contract.ProfileName) bool {
		p, err := view(name)
		return err != nil || acpProvider(p.Harness) == "" && routes.Affects(p.Model.ID)
	}
	return release
}

func (a *AccountActions) checkACPAccount(ctx context.Context, target contract.Account) error {
	lookup := a.service.store.AgyAccountExists
	if target.Provider == contract.ProviderVibe {
		lookup = a.service.store.VibeAccountExists
	}
	exists, err := lookup(ctx, target.ID)
	if err == nil && !exists {
		return errAccountMissing
	}
	return err
}

// beginSwitch is the last check and the hold, under the lock Remove takes: the account is still there, and from the hold on
// Remove refuses it.
func (a *AccountActions) beginSwitch(ctx context.Context, target contract.Account, firstPiG bool, expected *store.LegacyRoutes) (store.ProviderActivation, private.Activation, error) {
	var routes store.LegacyRoutes
	if firstPiG {
		catalog, err := a.catalog(ctx)
		if err != nil {
			return store.ProviderActivation{}, private.Activation{}, err
		}
		routes = catalog.legacyRoutes(target.Provider)
		if expected != nil {
			if !maps.Equal(routes.Models, expected.Models) {
				return store.ProviderActivation{}, private.Activation{}, errLegacyRoutesChanged
			}
			routes.ExpectedProxyID = expected.ExpectedProxyID
		}
	}
	a.removeMu.Lock()
	defer a.removeMu.Unlock()
	var err error
	if target.Provider == contract.ProviderAgy || target.Provider == contract.ProviderVibe {
		err = a.checkACPAccount(ctx, target)
	} else {
		_, err = a.service.store.AccountProxyID(ctx, target.ID)
	}
	if err != nil {
		return store.ProviderActivation{}, private.Activation{}, err
	}
	if firstPiG {
		defer a.bindLegacyProfiles(&routes)()
		// Cover the commit: a request either blocks this first switch or
		// registers afterwards and rechecks the changed activation revision.
		a.flights.mu.Lock()
		defer a.flights.mu.Unlock()
		if len(a.flights.running[target.Provider]) != 0 {
			return store.ProviderActivation{}, private.Activation{}, store.ErrLegacyWork
		}
	}
	if engine := a.service.runtime.ctx; expected != nil && engine != nil && engine.Err() != nil {
		return store.ProviderActivation{}, private.Activation{}, engine.Err()
	}
	return a.service.store.BeginProviderSwitch(ctx, routes, target.Provider, target.ID, a.service.now())
}

// runSwitch carries a begun switch through steps 2 to 6. It returns the provider's row as the switch left it. Engine shutdown
// never waits for it: once the store closes it stops where it is, and the next start recovers the switch.
func (a *AccountActions) runSwitch(ctx context.Context, before store.ProviderActivation, attempt private.Activation, sessions []contract.SessionID, mode switchMode) (store.ProviderActivation, *contract.Error) {
	provider := attempt.Provider
	// Even if the new launch fails, an explicit abandonment can now have
	// a retired source to clean. The store excludes live and pending sources.
	defer a.cleanRefreshes(ctx)
	live := before.Live
	left := func(state contract.ProviderSwitchState, detail string) store.ProviderActivation {
		row := before
		row.State, row.Attempt, row.Live, row.Detail = state, attempt, live, detail
		return row
	}
	// Keep the route closed and the last known live identity recorded. Even
	// after a clean stop, peers need to see recovery until a replacement serves.
	var transfer *store.RefreshTransfer
	hold := func(cause error) (store.ProviderActivation, *contract.Error) {
		detail := cause.Error()
		// Only a safety refusal ends automatic recovery of a refresh. A
		// failed launch retains the same source and exact expected workers.
		unsafe := transfer != nil && (errors.Is(cause, providerhost.ErrRefreshUnsafe) || errors.Is(cause, providerhost.ErrRuntimeLost))
		if !unsafe && (mode == switchRecover || transfer != nil) {
			a.flights.end(provider)
			if live.Account != "" {
				a.runtimes.Revoke(live)
			}
			if mode != switchRecover {
				a.RecoverLostRuntime(before.Activation)
				detail += "; the engine will retry this refresh automatically"
			}
			return left(contract.ProviderSwitching, detail), &contract.Error{Code: contract.ErrUnavailable, Message: detail}
		}
		if err := a.service.store.HoldProviderSwitch(ctx, attempt, detail, a.service.now()); err != nil {
			log.Printf("provider %s: hold the switch to %s: %v", provider, attempt.Account, err)
		}
		if mode == switchRefresh || transfer != nil {
			return left(contract.ProviderHeld, detail), &contract.Error{Code: contract.ErrUnavailable, Message: detail + "; the provider is held. Check the runtime identity and recover with dyna account activate; refresh cannot recover a hold"}
		}
		a.flights.end(provider)
		if live.Account != "" {
			a.runtimes.Revoke(live)
		}
		return left(contract.ProviderHeld, detail), &contract.Error{Code: contract.ErrUnavailable, Message: fmt.Sprintf("%s; the provider is held and serves nothing: run the switch again to finish it", detail)}
	}
	stopped := func(state contract.ProviderSwitchState) (store.ProviderActivation, *contract.Error) {
		row := left(state, "the engine stopped during the switch")
		return row, &contract.Error{Code: contract.ErrUnavailable, Message: row.Detail}
	}
	every := a.switchPoll
	if every == 0 {
		every = time.Second
	}
	// Only a normal switch off a serving provider drains; held, refresh and lost-runtime recovery start in switching.
	if mode == switchNormal && before.State != contract.ProviderHeld {
		wait := a.switchWait
		if wait == 0 {
			wait = 5 * time.Minute
		}
		deadline := time.Now().Add(wait)
		// First PiG activation already proved quiescence at Begin. A new,
		// unrelated agent is not part of its drain.
		for before.Provider != "" {
			running, err := a.service.store.ProviderWork(ctx, sessions)
			if err != nil {
				return hold(fmt.Errorf("counting the work running on the old account failed: %w", err))
			}
			if running+a.flights.count(provider) == 0 || !time.Now().Before(deadline) {
				break
			}
			select {
			case <-time.After(every):
			case <-a.service.store.Done():
				return stopped(contract.ProviderDraining)
			}
		}
		if err := a.service.store.CloseProviderRoute(ctx, attempt, a.service.now()); err != nil {
			return hold(fmt.Errorf("closing the provider's route failed: %w", err))
		}
	}
	if mode != switchRefresh {
		a.flights.end(provider)
		if live.Account != "" {
			a.runtimes.Revoke(live)
		}
		// An ended request returns as soon as its proxied call sees the cancel.
		for deadline := time.Now().Add(10 * time.Second); a.flights.count(provider) > 0; {
			if !time.Now().Before(deadline) {
				return hold(fmt.Errorf("%d model requests on the old account did not end", a.flights.count(provider)))
			}
			select {
			case <-time.After(every / 10):
			case <-a.service.store.Done():
				return stopped(contract.ProviderSwitching)
			}
		}
	}
	stop, abort := a.runtimes.Stop, a.runtimes.Stop
	if live == before.Activation && (mode == switchRefresh || before.Recovering() || before.State == contract.ProviderHeld) {
		stop = a.runtimes.StopPublished
	}
	if before.Account == attempt.Account {
		var err error
		transfer, err = a.service.store.RefreshTransfer(ctx, before.Activation)
		if err != nil {
			return hold(err)
		}
		if transfer != nil {
			abort = func(ctx context.Context, live private.Activation) error {
				return a.runtimes.AbortRefresh(ctx, before.Activation, live)
			}
			stop = abort
			if live == before.Activation {
				stop = func(ctx context.Context, source private.Activation) error {
					return a.runtimes.StopForRefresh(ctx, source, transfer.Workers)
				}
			}
		}
	}
	if live.Account != "" {
		if err := a.stopLive(ctx, live, stop); err != nil {
			return hold(err)
		}
		live = private.Activation{}
	}
	// A clear or a close can remove owners while the host stops. The route
	// is already closed, so no new worker can join this transfer.
	if transfer != nil {
		var err error
		transfer, err = a.service.store.RefreshTransfer(ctx, before.Activation)
		if err != nil {
			return hold(err)
		}
	}
	// The attempt is recorded as the live runtime before it may run, so whatever happens to this run, the next one stops it.
	if err := a.service.store.ProviderRuntimeStarting(ctx, attempt, a.service.now()); err != nil {
		return hold(fmt.Errorf("recording the new runtime failed: %w", err))
	}
	live = attempt
	var err error
	if transfer != nil {
		err = a.runtimes.StartRefresh(ctx, before.Activation, attempt, transfer.Workers)
	} else {
		err = a.runtimes.Start(ctx, attempt)
	}
	if err != nil {
		err = fmt.Errorf("starting the runtime of %s failed: %w", attempt.Account, err)
		if stop := a.stopLive(ctx, attempt, abort); stop != nil {
			err = errors.Join(err, stop)
		} else {
			live = private.Activation{}
		}
		return hold(err)
	}
	if err := a.service.store.PublishProviderReplacement(ctx, attempt, transfer, a.service.now()); err != nil {
		return hold(fmt.Errorf("publishing the new account failed: %w", err))
	}
	a.cancelSupersededRecovery(attempt)
	return store.ProviderActivation{Activation: attempt, State: contract.ProviderActive, Live: attempt}, nil
}

// stopLive stops the provider's recorded live runtime, ending its links first, and records it stopped once the stop is
// confirmed. The provider serves nothing meanwhile.
func (a *AccountActions) stopLive(ctx context.Context, live private.Activation, stop func(context.Context, private.Activation) error) error {
	if err := a.runtimes.Revoke(live); err != nil {
		return fmt.Errorf("revoking provider egress: %w", err)
	}
	if err := stop(ctx, live); err != nil {
		return fmt.Errorf("stopping the runtime of %s (generation %d) failed: %w", live.Account, live.Generation, err)
	}
	if err := a.service.store.ProviderRuntimeStopped(ctx, live, a.service.now()); err != nil {
		return fmt.Errorf("recording the runtime of %s (generation %d) stopped failed: %w", live.Account, live.Generation, err)
	}
	return nil
}

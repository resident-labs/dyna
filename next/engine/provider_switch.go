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
		return a.activateAgy(ctx, req)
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

// activateAgy is AccountsActivate for an added Antigravity account. Every activation needs the Antigravity cutover verified
// first.
func (a *AccountActions) activateAgy(ctx context.Context, req contract.AccountsActivateRequest) (contract.AccountsActivateResponse, *contract.Error) {
	account, err := a.agyAccountOf(ctx, string(req.Account))
	if err != nil {
		return contract.AccountsActivateResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "account not found"}
	}
	target := contract.Account{ID: account.ID, Provider: contract.ProviderAgy, Label: account.Label}
	out, problem := a.activationPreview(ctx, target)
	if problem != nil {
		return out, problem
	}
	// A cutover that could not begin is refused before anything changes, in the preview too: beginning it is for good.
	if err := a.service.store.AgyCutoverPossible(ctx); errors.Is(err, store.ErrAgyCutoverImpossible) {
		return out, &contract.Error{Code: contract.ErrConflict, Message: err.Error() + "; nothing was changed"}
	} else if err != nil {
		return out, failure(err)
	}
	if !req.Confirm {
		return out, a.agyCutoverPreview(ctx, &out)
	}
	// Before the cutover, which holds Antigravity once it begins.
	if problem := a.packagesRefusal(ctx, out); problem != nil {
		return out, problem
	}
	if a.runtimes == nil || !slices.Contains(a.activationHarnesses, contract.HarnessAgy) {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "Antigravity activation is not available on this engine; nothing was changed"}
	}
	if a.agyVerifier == nil {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "this engine cannot verify that legacy agy is retired; nothing was changed"}
	}
	// One admission before anything changes: the switch's, and the legacy agy operations' exclusion, which account removal
	// takes too, held through the cutover and the switch, so no legacy `agy use`, import or seed can run across the cutover,
	// nor a second activation, and the account and its sign-in stay.
	if !a.switchMu.TryLock() {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "another account switch is running; wait for it to end; nothing was changed"}
	}
	defer a.switchMu.Unlock()
	end, ok := a.service.AgyExclusive()
	if !ok {
		return out, &contract.Error{Code: contract.ErrConflict, Message: errAgyBusy.Error() + "; nothing was changed"}
	}
	defer end()
	if exists, err := a.service.store.AgyAccountExists(ctx, account.ID); err != nil {
		return out, failure(err)
	} else if !exists {
		return out, &contract.Error{Code: contract.ErrNotFound, Message: "account not found"}
	}
	if info, err := os.Stat(a.service.layout.HostAgyToken(string(account.ID))); err != nil || !info.Mode().IsRegular() {
		return out, &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("%s has no stored sign-in; remove it and add it again", account.Label)}
	}
	if problem := a.agyCutover(ctx); problem != nil {
		return out, problem
	}
	return a.switchTo(ctx, out, target)
}

// agyCutoverPreview adds what beginning the cutover would reserve and leave unproven to the preview, from the same
// read-only inspection the confirmed activation makes, or says why it would be refused. Nothing once it began.
func (a *AccountActions) agyCutoverPreview(ctx context.Context, out *contract.AccountsActivateResponse) *contract.Error {
	if _, begun, err := a.service.store.AgyCutover(ctx); err != nil {
		return failure(err)
	} else if begun {
		return nil
	}
	if a.agyVerifier == nil {
		return &contract.Error{Code: contract.ErrUnavailable, Message: "this engine cannot verify that legacy agy is retired"}
	}
	plan, err := a.service.store.PlanAgyCutover(ctx, func(ctx context.Context, snapshot store.HostRegistrationSnapshot) ([]store.AgyHostEvidence, error) {
		return a.agyVerifier.Verify(ctx, "", snapshot, time.Minute)
	})
	if errors.Is(err, store.ErrAgyCutoverImpossible) {
		return &contract.Error{Code: contract.ErrConflict, Message: err.Error()}
	}
	if err != nil {
		return failure(err)
	}
	closed, partial, err := a.service.store.AgyUnproven(ctx)
	if err != nil {
		return failure(err)
	}
	preview := &contract.AgyCutoverPreview{Retained: []contract.RetainedWorkspace{}, Unproven: []contract.UnprovenHost{}, PreLedger: partial}
	for _, e := range plan.Evidence {
		if e.ExecOnly() {
			preview.ExecOnly = append(preview.ExecOnly, contract.AgyExecOnlyHost{Host: e.Host, Registration: e.Registration})
		}
	}
	for _, r := range plan.Retained {
		preview.Retained = append(preview.Retained, contract.RetainedWorkspace{Host: r.Host, Box: r.Namespace.Box, Room: r.Room, Session: r.Session})
	}
	for _, r := range closed {
		preview.Unproven = append(preview.Unproven, contract.UnprovenHost{Host: r.Host, Registration: r.ID})
	}
	out.AgyCutover = preview
	return nil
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
		if err := a.stopLive(ctx, row.Live, a.runtimes.Stop); err != nil {
			out.Activation = &contract.ProviderActivation{Provider: provider, Account: row.Account, State: row.State, Target: row.Attempt.Account, Detail: row.Detail}
			return out, &contract.Error{Code: contract.ErrUnavailable, Message: fmt.Sprintf("%v; the provider stays held and nothing was changed: run the switch again", err)}
		}
	}
	_, governed := snapshot.Providers[provider]
	before, attempt, err := a.beginSwitch(ctx, target, !governed && provider != contract.ProviderAgy, nil)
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

func (a *AccountActions) finishSwitch(ctx context.Context, out contract.AccountsActivateResponse, before store.ProviderActivation, attempt private.Activation) (contract.AccountsActivateResponse, *contract.Error) {
	sessions := make([]contract.SessionID, len(out.Sessions))
	for i, session := range out.Sessions {
		sessions[i] = session.Session
	}
	row, problem := a.runSwitch(ctx, before, attempt, sessions, false)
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

// AgyLegacyVerifier inspects, read-only, the hosts of a registration snapshot for any legacy agy program with access to a
// sign-in: before the cutover begins when cutover is empty, else for that held cutover. It returns one entry per open
// registration in snapshot order. Each host has hostLimit including the driver gate; an error invalidates the batch.
type AgyLegacyVerifier interface {
	Verify(ctx context.Context, cutover string, snapshot store.HostRegistrationSnapshot, hostLimit time.Duration) ([]store.AgyHostEvidence, error)
}

// SetAgyVerifier supplies read-only host inspection, independently of activation.
func (a *AccountActions) SetAgyVerifier(v AgyLegacyVerifier) { a.agyVerifier = v }

// agyCutover carries the one-time move of Antigravity out of boxes to its verified end, or says what it waits for. Nothing
// begins unless no legacy agy box runs, every compute registration passes strict inventory, host-command-only
// identities are accounted for and every workspace left with legacy agy state can be reserved; otherwise it refuses with
// nothing changed. Hosts outside Dyna's reach, which it had before its ledger began or whose registration ended, are
// recorded unproven. It changes no saved data: every account, sign-in and copy stays where it is, and each workspace with
// legacy agy state is kept, untouched, for good.
//
//  1. The cutover begins, durably and for good: from here no legacy agy box takes a turn or a compaction or opens an agy
//     exit, none mounts the host's agy program or sign-in, and `dyna agy use`, `agy import --active` and host seeding are
//     refused. Antigravity is held.
//  2. No box with the agy harness or agy mounts may run.
//  3. Every registered host is inspected again for this cutover, and the store records it verified only when the hosts are
//     still those inspected, compute passed strict inventory and host-command-only identities still match.
//
// A step that waits leaves the cutover begun and Antigravity held; running the activation again carries on from it.
func (a *AccountActions) agyCutover(ctx context.Context) *contract.Error {
	use, err := a.service.store.AgyUse(ctx)
	if err != nil {
		return failure(err)
	}
	if use.Held {
		return &contract.Error{Code: contract.ErrConflict, Message: "a `dyna agy use` switch is unfinished; finish it first; nothing was changed"}
	}
	cutover, begun, err := a.service.store.AgyCutover(ctx)
	if err != nil {
		return failure(err)
	}
	if !begun {
		if n, err := a.service.store.LegacyAgyBoxes(ctx); err != nil {
			return failure(err)
		} else if n > 0 {
			return &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("%d legacy agy boxes still run; stop them first; nothing was changed", n)}
		}
		plan, err := a.service.store.PlanAgyCutover(ctx, func(ctx context.Context, snapshot store.HostRegistrationSnapshot) ([]store.AgyHostEvidence, error) {
			return a.agyVerifier.Verify(ctx, "", snapshot, time.Minute)
		})
		if err == nil {
			cutover, err = a.service.store.BeginAgyCutover(ctx, plan, a.service.now())
		}
		if errors.Is(err, store.ErrAgyCutoverImpossible) {
			return &contract.Error{Code: contract.ErrConflict, Message: err.Error() + "; nothing was changed"}
		}
		if err != nil {
			return failure(err)
		}
	}
	if cutover.Verified {
		return nil
	}
	if n, err := a.service.store.LegacyAgyBoxes(ctx); err != nil {
		return failure(err)
	} else if n > 0 {
		return &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("%d legacy agy boxes still run; they take no turn now; Antigravity stays held: run the activation again once they have stopped", n)}
	}
	snapshot, err := a.service.store.HostRegistrations(ctx)
	if err != nil {
		return failure(err)
	}
	evidence, err := a.agyVerifier.Verify(ctx, cutover.ID, snapshot, time.Minute)
	if err != nil {
		return &contract.Error{Code: contract.ErrUnavailable, Message: fmt.Sprintf("verifying that legacy agy is retired failed: %v; Antigravity stays held and nothing was activated", err)}
	}
	problems, err := a.service.store.RecordAgyEvidence(ctx, cutover.ID, snapshot.Revision, evidence, a.service.now())
	if err != nil {
		return failure(err)
	}
	if len(problems) > 0 {
		return &contract.Error{Code: contract.ErrConflict, Message: "a legacy agy program may still have access to a sign-in: " + strings.Join(problems, "; ") + "; Antigravity stays held and nothing was activated"}
	}
	return nil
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
		return err != nil || p.Harness != contract.HarnessAgy && routes.Affects(p.Model.ID)
	}
	return release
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
	if target.Provider == contract.ProviderAgy {
		var exists bool
		if exists, err = a.service.store.AgyAccountExists(ctx, target.ID); err == nil && !exists {
			err = errAccountMissing
		}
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
// never waits for it: once the store closes it stops where it is, and the next start holds the provider for the owner.
func (a *AccountActions) runSwitch(ctx context.Context, before store.ProviderActivation, attempt private.Activation, sessions []contract.SessionID, refresh bool) (store.ProviderActivation, *contract.Error) {
	provider := attempt.Provider
	live := before.Live
	left := func(state contract.ProviderSwitchState, detail string) store.ProviderActivation {
		row := before
		row.State, row.Attempt, row.Live, row.Detail = state, attempt, live, detail
		return row
	}
	// A hold also ends whatever still runs on the old account: a held provider serves nothing.
	hold := func(detail string) (store.ProviderActivation, *contract.Error) {
		if err := a.service.store.HoldProviderSwitch(ctx, attempt, detail, a.service.now()); err != nil {
			log.Printf("provider %s: hold the switch to %s: %v", provider, attempt.Account, err)
		}
		if refresh {
			return left(contract.ProviderHeld, detail), &contract.Error{Code: contract.ErrUnavailable, Message: detail + "; the provider is held. Check the runtime identity and recover with dyna account activate; refresh cannot recover a hold"}
		}
		a.flights.end(provider)
		if live.Account != "" {
			a.runtimes.Revoke(live)
		}
		return left(contract.ProviderHeld, detail), &contract.Error{Code: contract.ErrUnavailable, Message: fmt.Sprintf("%s; the provider is held and serves nothing: run the switch again to finish it", detail)}
	}
	stopped := func(state contract.ProviderSwitchState) (store.ProviderActivation, *contract.Error) {
		row := left(state, "the engine stopped during the switch; it holds the provider when it starts again")
		return row, &contract.Error{Code: contract.ErrUnavailable, Message: row.Detail}
	}
	every := a.switchPoll
	if every == 0 {
		every = time.Second
	}
	// Only a provider that was serving drains; a held one's route stayed closed.
	if !refresh && before.State != contract.ProviderHeld {
		wait := a.switchWait
		if wait == 0 {
			wait = 5 * time.Minute
		}
		deadline := time.Now().Add(wait)
		// First PiG activation already proved quiescence at Begin. A new,
		// unrelated agent is not part of its drain.
		for before.Provider != "" || provider == contract.ProviderAgy {
			running, err := a.service.store.ProviderWork(ctx, sessions)
			if err != nil {
				return hold(fmt.Sprintf("counting the work running on the old account failed: %v", err))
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
			return hold(fmt.Sprintf("closing the provider's route failed: %v", err))
		}
	}
	stop := a.runtimes.Stop
	if refresh {
		// Refresh closed the idle route in Begin. There is nothing to drain
		// or cancel, and no interrupted launch to clean up without proof.
		stop = a.runtimes.StopPublished
	} else {
		a.flights.end(provider)
		if live.Account != "" {
			a.runtimes.Revoke(live)
		}
		// An ended request returns as soon as its proxied call sees the cancel.
		for deadline := time.Now().Add(10 * time.Second); a.flights.count(provider) > 0; {
			if !time.Now().Before(deadline) {
				return hold(fmt.Sprintf("%d model requests on the old account did not end", a.flights.count(provider)))
			}
			select {
			case <-time.After(every / 10):
			case <-a.service.store.Done():
				return stopped(contract.ProviderSwitching)
			}
		}
	}
	if live.Account != "" {
		if err := a.stopLive(ctx, live, stop); err != nil {
			return hold(err.Error())
		}
		live = private.Activation{}
	}
	// The attempt is recorded as the live runtime before it may run, so whatever happens to this run, the next one stops it.
	if err := a.service.store.ProviderRuntimeStarting(ctx, attempt, a.service.now()); err != nil {
		return hold(fmt.Sprintf("recording the new runtime failed: %v", err))
	}
	live = attempt
	if err := a.runtimes.Start(ctx, attempt); err != nil {
		detail := fmt.Sprintf("starting the runtime of %s failed: %v", attempt.Account, err)
		if stop := a.stopLive(ctx, attempt, a.runtimes.Stop); stop != nil {
			detail += ", and " + stop.Error()
		} else {
			live = private.Activation{}
		}
		return hold(detail)
	}
	if err := a.service.store.PublishProviderActivation(ctx, attempt, a.service.now()); err != nil {
		return hold(fmt.Sprintf("publishing the new account failed: %v", err))
	}
	return store.ProviderActivation{Activation: attempt, State: contract.ProviderActive, Live: attempt}, nil
}

// stopLive stops the provider's recorded live runtime, ending its links first, and records it stopped once the stop is
// confirmed. The provider serves nothing meanwhile.
func (a *AccountActions) stopLive(ctx context.Context, live private.Activation, stop func(context.Context, private.Activation) error) error {
	a.runtimes.Revoke(live)
	if err := stop(ctx, live); err != nil {
		return fmt.Errorf("stopping the runtime of %s (generation %d) failed: %w", live.Account, live.Generation, err)
	}
	if err := a.service.store.ProviderRuntimeStopped(ctx, live, a.service.now()); err != nil {
		return fmt.Errorf("recording the runtime of %s (generation %d) stopped failed: %w", live.Account, live.Generation, err)
	}
	return nil
}

// HoldActivation holds a governed provider whose runtime the engine cannot vouch for any more: a conversation whose retirement
// was not confirmed, or a runtime that was lost. Nothing of the provider is admitted or served until the owner runs a switch,
// to the same account or another, which stops the runtime and verifies it gone before it starts a fresh generation. A
// stale activation changes nothing. The owner sees the detail in the accounts list.
func (a *AccountActions) HoldActivation(ctx context.Context, activation private.Activation, detail string) error {
	held, err := a.service.store.HoldActivation(ctx, activation, detail, a.service.now())
	if err == nil && held {
		a.flights.end(activation.Provider)
		if a.runtimes != nil {
			a.runtimes.Revoke(activation)
		}
		log.Printf("provider %s: held at generation %d: %s", activation.Provider, activation.Generation, detail)
	}
	return err
}

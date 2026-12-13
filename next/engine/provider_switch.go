package engine

import (
	"context"
	"fmt"
	"log"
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
//  4. The old runtime is stopped and verified gone, and so is any a held switch started.
//  5. The new account's runtime starts, from a generation no activation has had.
//  6. Only then is the new activation published, and the sessions waiting with work are woken.
//
// A step that fails holds the provider, which then serves nothing, and says what failed; running the switch again finishes
// it. The steps are durable: an engine that stops mid-switch holds it too. Other providers are untouched, and no switch is
// ever automatic. The owner only.
func (a *AccountActions) AccountsActivate(ctx context.Context, caller contract.Principal, req contract.AccountsActivateRequest) (contract.AccountsActivateResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalOwner {
		return contract.AccountsActivateResponse{}, forbidden()
	}
	if agy, err := a.service.store.AgyAccountExists(ctx, req.Account); err != nil {
		return contract.AccountsActivateResponse{}, failure(err)
	} else if agy {
		return a.activateAgy(ctx, req)
	}
	// The owner sees the accounts' models as the proxy lists them now.
	if err := a.loadModels(ctx); err != nil {
		return contract.AccountsActivateResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable"}
	}
	bindings, err := a.service.store.Accounts(ctx)
	if err != nil {
		return contract.AccountsActivateResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable"}
	}
	index := slices.IndexFunc(bindings, func(b private.AccountBinding) bool { return b.Account.ID == req.Account })
	if index < 0 {
		return contract.AccountsActivateResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "account not found"}
	}
	target := bindings[index]
	out, problem := a.activationPreview(ctx, target.Account)
	if problem != nil || !req.Confirm {
		return out, problem
	}
	if a.runtimes == nil {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "provider runtimes are not available on this engine; nothing was changed"}
	}
	credentials, err := a.credentials(ctx)
	if err != nil {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable"}
	}
	if credential := slices.IndexFunc(credentials, func(c model.Credential) bool { return c.ID == target.ProxyID }); credential < 0 || !a.signedIn(credentials[credential]) {
		return out, &contract.Error{Code: contract.ErrConflict, Message: errAccountSignedOut.Error()}
	}
	return a.switchTo(ctx, out, target.Account)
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
	if problem != nil || !req.Confirm {
		return out, problem
	}
	if a.runtimes == nil {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "provider runtimes are not available on this engine; nothing was changed"}
	}
	if info, err := os.Stat(a.service.layout.HostAgyToken(string(account.ID))); err != nil || !info.Mode().IsRegular() {
		return out, &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("%s has no stored sign-in; remove it and add it again", account.Label)}
	}
	if a.agyVerifier == nil {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "this engine cannot verify that legacy agy is retired; nothing was changed"}
	}
	if problem := a.agyCutover(ctx); problem != nil {
		return out, problem
	}
	return a.switchTo(ctx, out, target)
}

// switchTo begins the confirmed switch to target and carries it to its end or its hold.
func (a *AccountActions) switchTo(ctx context.Context, out contract.AccountsActivateResponse, target contract.Account) (contract.AccountsActivateResponse, *contract.Error) {
	provider := target.Provider
	if !a.switchMu.TryLock() {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "another account switch is running; wait for it to end"}
	}
	defer a.switchMu.Unlock()
	snapshot, err := a.service.store.ProviderActivations(ctx)
	if err != nil {
		return out, failure(err)
	}
	if row, ok := snapshot.Providers[provider]; ok && row.State == contract.ProviderActive && row.Account == target.ID {
		return out, &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("%s is the active account already", target.Label)}
	}
	before, attempt, err := a.beginSwitch(ctx, target)
	if err != nil {
		return out, failure(err)
	}
	// Admission is closed from here: the switch runs to its end or its hold even if the caller goes away.
	ctx = context.WithoutCancel(ctx)
	sessions := make([]contract.SessionID, len(out.Sessions))
	for i, session := range out.Sessions {
		sessions[i] = session.Session
	}
	row, problem := a.runSwitch(ctx, before, attempt, sessions)
	out.Activation = &contract.ProviderActivation{Provider: provider, Account: row.Account, State: row.State, Target: row.Attempt.Account, Detail: row.Detail}
	return out, problem
}

// activationPreview lists the open sessions the provider would serve with target active, the session's own conversation or
// the agents of its live workflows, with what would hold each and whether the session would be stranded: its conversations
// split between governed providers, which run only in compute-only boxes, and legacy ones, which never share a box with
// them. It also lists the provider's models that another provider serves too with no profile naming either.
func (a *AccountActions) activationPreview(ctx context.Context, target contract.Account) (contract.AccountsActivateResponse, *contract.Error) {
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
			r, err := a.resolve(ctx, func(context.Context) (accountCatalog, error) { return catalog, nil }, after, session.Room, pin, choice.ID, a.service.profiles.Harness(profile), a.namedProvider)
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
			if entry.Hold == "" {
				entry.Hold = r.hold
			}
			if i > 0 {
				entry.Workflows = append(entry.Workflows, profile)
			}
		}
		if affected {
			entry.Stranded = governed && legacy
			out.Sessions = append(out.Sessions, entry)
		}
	}
	return out, nil
}

// AgyLegacyVerifier inspects, read-only, every managed host and box volume, current and historical, for any legacy agy CLI or
// sign-in copy, for one cutover. It returns one entry per host it knows of; an error says the inventory itself could not be
// taken. Absent hosts are not safe: a host it cannot prove clean is an unverified entry.
type AgyLegacyVerifier interface {
	Verify(ctx context.Context, cutover string) ([]store.AgyHostEvidence, error)
}

// SetAgyVerifier lets the owner activate Antigravity accounts.
func (a *AccountActions) SetAgyVerifier(v AgyLegacyVerifier) { a.agyVerifier = v }

// agyCutover carries the one-time move of Antigravity out of boxes to its verified end, or says what it waits for:
//
//  1. The cutover begins, durably and for good: from here no legacy agy box takes a turn or a compaction, none mounts the
//     host's agy program or sign-in, and `dyna agy use`, `agy import --active` and host seeding are refused.
//  2. Running legacy agy turns get the bound they get in a legacy switch to end.
//  3. No box with the agy harness or agy mounts may still run.
//  4. The verifier inspects every host and volume for this cutover. It verifies only when it names hosts, verifies every one,
//     and covers every host registered when its evidence is recorded.
//
// A step that waits leaves the cutover begun; running the activation again carries on from it.
func (a *AccountActions) agyCutover(ctx context.Context) *contract.Error {
	use, err := a.service.store.AgyUse(ctx)
	if err != nil {
		return failure(err)
	}
	if use.Held {
		return &contract.Error{Code: contract.ErrConflict, Message: "a `dyna agy use` switch is unfinished; finish it first"}
	}
	cutover, err := a.service.store.BeginAgyCutover(ctx, a.service.now())
	if err != nil {
		return failure(err)
	}
	if cutover.Verified {
		return nil
	}
	if left, err := a.waitAgyTurns(ctx); err != nil {
		return failure(err)
	} else if left > 0 {
		return &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("%d legacy agy turns are still running; they take no new turn now: run the activation again once they end", left)}
	}
	if n, err := a.service.store.LegacyAgyBoxes(ctx); err != nil {
		return failure(err)
	} else if n > 0 {
		return &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("%d legacy agy boxes still run; they take no turn now: run the activation again once they have stopped", n)}
	}
	evidence, err := a.agyVerifier.Verify(ctx, cutover.ID)
	if err != nil {
		return &contract.Error{Code: contract.ErrUnavailable, Message: fmt.Sprintf("verifying that legacy agy is retired failed: %v; nothing was activated", err)}
	}
	recorded, verified, err := a.service.store.RecordAgyEvidence(ctx, cutover.ID, evidence, a.service.now())
	if err != nil {
		return failure(err)
	}
	if !verified {
		var unverified []string
		for _, host := range recorded {
			if !host.Verified {
				unverified = append(unverified, fmt.Sprintf("%s (%s)", host.Host, host.Detail))
			}
		}
		if len(recorded) == 0 {
			unverified = append(unverified, "no host was inventoried")
		}
		return &contract.Error{Code: contract.ErrConflict, Message: "legacy agy is not verified retired on: " + strings.Join(unverified, ", ") + "; nothing was activated"}
	}
	return nil
}

// beginSwitch is the last check and the hold, under the lock Remove takes: the account is still there, and from the hold on
// Remove refuses it.
func (a *AccountActions) beginSwitch(ctx context.Context, target contract.Account) (store.ProviderActivation, private.Activation, error) {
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
	return a.service.store.BeginProviderSwitch(ctx, target.Provider, target.ID, a.service.now())
}

// runSwitch carries a begun switch through steps 2 to 6. It returns the provider's row as the switch left it. Engine shutdown
// never waits for it: once the store closes it stops where it is, and the next start holds the provider for the owner.
func (a *AccountActions) runSwitch(ctx context.Context, before store.ProviderActivation, attempt private.Activation, sessions []contract.SessionID) (store.ProviderActivation, *contract.Error) {
	provider := attempt.Provider
	hold := func(detail string) (store.ProviderActivation, *contract.Error) {
		if err := a.service.store.HoldProviderSwitch(ctx, attempt, detail, a.service.now()); err != nil {
			log.Printf("provider %s: hold the switch to %s: %v", provider, attempt.Account, err)
		}
		row := before
		row.State, row.Attempt, row.Detail = contract.ProviderHeld, attempt, detail
		return row, &contract.Error{Code: contract.ErrUnavailable, Message: fmt.Sprintf("%s; the provider is held and serves nothing: run the same switch again to finish it", detail)}
	}
	wait, every := a.switchWait, a.switchPoll
	if wait == 0 {
		wait = 5 * time.Minute
	}
	if every == 0 {
		every = time.Second
	}
	stopped := func(state contract.ProviderSwitchState) (store.ProviderActivation, *contract.Error) {
		row := before
		row.State, row.Attempt, row.Detail = state, attempt, "the engine stopped during the switch; it holds the provider when it starts again"
		return row, &contract.Error{Code: contract.ErrUnavailable, Message: row.Detail}
	}
	deadline := time.Now().Add(wait)
	for {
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
	a.flights.end(provider)
	if before.Account != "" {
		a.runtimes.Revoke(before.Activation)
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
	for _, old := range []private.Activation{before.Activation, before.Attempt} {
		if old.Account == "" {
			continue
		}
		if err := a.runtimes.Stop(ctx, old); err != nil {
			return hold(fmt.Sprintf("stopping the runtime of %s (generation %d) failed: %v", old.Account, old.Generation, err))
		}
	}
	if err := a.runtimes.Start(ctx, attempt); err != nil {
		detail := fmt.Sprintf("starting the runtime of %s failed: %v", attempt.Account, err)
		if stop := a.runtimes.Stop(ctx, attempt); stop != nil {
			detail += fmt.Sprintf(", and stopping what it started failed: %v", stop)
		}
		return hold(detail)
	}
	if err := a.service.store.PublishProviderActivation(ctx, attempt, a.service.now()); err != nil {
		return hold(fmt.Sprintf("publishing the new account failed: %v", err))
	}
	return store.ProviderActivation{Activation: attempt, State: contract.ProviderActive}, nil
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

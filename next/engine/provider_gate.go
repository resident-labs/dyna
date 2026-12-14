package engine

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

// ProviderRuntimes runs each governed provider's runtime, one per activation. Stop returns nil only once the activation's
// runtime is verified gone (already gone included), and Start only once the new one is ready. Revoke ends every link the
// activation's runtime has open, such as its egress tunnels, and opens no new one; a switch calls it once the provider
// serves nothing, and a hold as it commits.
type ProviderRuntimes interface {
	Start(ctx context.Context, activation private.Activation) error
	Stop(ctx context.Context, activation private.Activation) error
	// StopPublished also requires an intact launch receipt, even if the name is absent.
	StopPublished(ctx context.Context, activation private.Activation) error
	Revoke(activation private.Activation)
}

// SetProviderRuntimes enables owner confirmation only for the named harnesses.
// Serving conversations or inspecting hosts alone never authorizes a cutover.
func (a *AccountActions) SetProviderRuntimes(runtimes ProviderRuntimes, harnesses ...contract.Harness) {
	a.runtimes = runtimes
	a.activationHarnesses = slices.Clone(harnesses)
}

// accountCatalog is which account providers serve each model, from the accounts and the models their credentials list.
type accountCatalog struct {
	bindings []private.AccountBinding
	serving  map[string][]contract.AccountProvider
}

// modelsTTL bounds how stale the credentials' model lists the gate decides with may be. They change when a provider's
// catalog moves, which needs no effect within seconds; a credential the cache has never seen makes it read again.
const modelsTTL = 15 * time.Second

// errCatalogLoading refuses an admission while the credentials' models were never read since the engine started; the read
// runs in the background and wakes the sessions that wait with work when it ends.
var errCatalogLoading = errors.New("the account list is loading; wait a moment and retry")

// catalog is the accounts, read from the store, and the providers that serve each model. Models older than modelsTTL, or a
// credential they lack, are read again from the proxy first.
func (a *AccountActions) catalog(ctx context.Context) (accountCatalog, error) {
	bindings, err := a.service.store.Accounts(ctx)
	if err != nil {
		return accountCatalog{}, err
	}
	if a.modelsStale(bindings) {
		if err := a.loadModels(ctx); err != nil {
			return accountCatalog{}, err
		}
	}
	return a.serving(bindings), nil
}

// cachedCatalog is catalog without reading the proxy, for a caller that holds the profile lock: stale models are read again
// in the background, and none read yet refuse with errCatalogLoading.
func (a *AccountActions) cachedCatalog(ctx context.Context) (accountCatalog, error) {
	bindings, err := a.service.store.Accounts(ctx)
	if err != nil {
		return accountCatalog{}, err
	}
	if a.modelsStale(bindings) && a.loading.CompareAndSwap(false, true) {
		go func() {
			defer a.loading.Store(false)
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			a.modelsMu.Lock()
			cold := a.models == nil
			a.modelsMu.Unlock()
			if err := a.loadModels(ctx); err != nil {
				log.Printf("accounts: read the credentials' models: %v", err)
			} else if cold {
				if err := a.service.store.WakeWaitingSessions(ctx); err != nil {
					log.Printf("accounts: wake the sessions waiting for the models: %v", err)
				}
			}
		}()
	}
	a.modelsMu.Lock()
	cold := a.models == nil
	a.modelsMu.Unlock()
	if cold {
		return accountCatalog{}, errCatalogLoading
	}
	return a.serving(bindings), nil
}

func (a *AccountActions) modelsStale(bindings []private.AccountBinding) bool {
	a.modelsMu.Lock()
	defer a.modelsMu.Unlock()
	return a.models == nil || time.Since(a.modelsAt) >= modelsTTL || slices.ContainsFunc(bindings, func(b private.AccountBinding) bool {
		_, ok := a.models[b.ProxyID]
		return !ok
	})
}

func (a *AccountActions) loadModels(ctx context.Context) error {
	credentials, err := a.credentials(ctx)
	if err != nil {
		return err
	}
	models := make(map[string][]string, len(credentials))
	for _, credential := range credentials {
		models[credential.ID] = credential.Models
	}
	a.modelsMu.Lock()
	a.models, a.modelsAt = models, time.Now()
	a.modelsMu.Unlock()
	return nil
}

// serving joins the accounts to the models their credentials list.
func (a *AccountActions) serving(bindings []private.AccountBinding) accountCatalog {
	a.modelsMu.Lock()
	defer a.modelsMu.Unlock()
	catalog := accountCatalog{bindings: bindings, serving: map[string][]contract.AccountProvider{}}
	for _, binding := range bindings {
		for _, id := range a.models[binding.ProxyID] {
			if !slices.Contains(catalog.serving[id], binding.Account.Provider) {
				catalog.serving[id] = append(catalog.serving[id], binding.Account.Provider)
			}
		}
	}
	return catalog
}

// namedProvider is the account provider the profiles name for a model, read when a model needs it.
func (a *AccountActions) namedProvider(id string) contract.AccountProvider {
	return a.service.profiles.ModelProvider(id)
}

// resolution is the provider that serves one model for one session, and what keeps the session from it.
type resolution struct {
	// provider is the one account provider the model resolves to; none when several legacy providers may serve it.
	provider contract.AccountProvider
	// governed says the provider has an activation row; row is it.
	governed bool
	row      store.ProviderActivation
	// proxyID is the governed provider's active account's credential.
	proxyID string
	// hold is ambiguous, room_denied or pin_conflict; the caller decides on a switch under way.
	hold contract.ProviderHold
}

// resolve settles which provider serves model for a session in room with pin. A model that no governed provider serves
// resolves as it always did. Where a governed provider is among several that serve it, the profiles' accountProvider
// decides, and without one the model is held: Dyna never picks between them.
func (a *AccountActions) resolve(ctx context.Context, read func(context.Context) (accountCatalog, error), snapshot store.ProviderActivations, room contract.RoomID, pin contract.AccountID, id string, harness contract.Harness, named func(string) contract.AccountProvider) (resolution, error) {
	if harness == contract.HarnessAgy {
		row, governed := snapshot.Providers[contract.ProviderAgy]
		r := resolution{provider: contract.ProviderAgy, governed: governed, row: row}
		if !governed || row.Account == "" {
			return r, nil
		}
		// Antigravity accounts have no credential in the proxy's catalog; the same decision holds a session from one.
		accounts, err := a.service.store.AgyAccounts(ctx)
		if err != nil {
			return r, err
		}
		catalog := accountCatalog{bindings: make([]private.AccountBinding, len(accounts))}
		for i, account := range accounts {
			catalog.bindings[i] = private.AccountBinding{Account: contract.Account{ID: account.ID, Provider: contract.ProviderAgy, Label: account.Label}}
		}
		index := slices.IndexFunc(catalog.bindings, func(b private.AccountBinding) bool { return b.Account.ID == row.Account })
		if index < 0 {
			return r, errors.New("the provider's active account is gone")
		}
		r.hold = sessionHold(catalog, catalog.bindings[index], room, pin)
		return r, nil
	}
	if len(snapshot.Providers) == 0 {
		return resolution{}, nil
	}
	catalog, err := read(ctx)
	if err != nil {
		return resolution{}, err
	}
	serving := catalog.serving[id]
	if !slices.ContainsFunc(serving, func(p contract.AccountProvider) bool { _, ok := snapshot.Providers[p]; return ok }) {
		return resolution{}, nil
	}
	provider := serving[0]
	if len(serving) > 1 {
		provider = named(id)
		if !slices.Contains(serving, provider) {
			return resolution{hold: contract.ProviderHoldAmbiguous}, nil
		}
	}
	row, governed := snapshot.Providers[provider]
	r := resolution{provider: provider, governed: governed, row: row}
	if !governed || row.Account == "" {
		return r, nil
	}
	index := slices.IndexFunc(catalog.bindings, func(b private.AccountBinding) bool { return b.Account.ID == row.Account })
	if index < 0 {
		return r, errors.New("the provider's active account is gone")
	}
	r.proxyID = catalog.bindings[index].ProxyID
	r.hold = sessionHold(catalog, catalog.bindings[index], room, pin)
	return r, nil
}

// sessionHold is what keeps a session in room with pin from an account: a room the account's allowlist leaves out, or the
// owner's choice of another account of its provider. Dyna neither widens the one nor overrides the other.
func sessionHold(catalog accountCatalog, account private.AccountBinding, room contract.RoomID, pin contract.AccountID) contract.ProviderHold {
	if len(account.Account.Rooms) > 0 && !slices.Contains(account.Account.Rooms, room) {
		return contract.ProviderHoldRoomDenied
	}
	if pin != "" && pin != account.Account.ID && slices.ContainsFunc(catalog.bindings, func(b private.AccountBinding) bool {
		return b.Account.ID == pin && b.Account.Provider == account.Account.Provider
	}) {
		return contract.ProviderHoldPinConflict
	}
	return ""
}

// admitTarget is the model a conversation's new work would run: the profile it resolved from, the effective model, the
// profile's harness, and the account provider the profiles name for the model, if any. Agent marks a workflow agent's own
// conversation, which loads no Pi packages.
type admitTarget struct {
	Profile         contract.ProfileName
	Model           contract.ModelChoice
	Harness         contract.Harness
	AccountProvider contract.AccountProvider
	Agent           bool
}

// admitModel decides whether new work of a session's conversation on target may start, and on which activation: the main
// conversation's target is the session's profile, an agent's its own, resolved from one snapshot of the profile registry. A
// provider whose switch is under way, a room the active account does not serve, an owner's choice of another account, a
// model two providers serve with none named, and Pi packages in the box of a PiG session hold the work. The caller records
// the admission with the work and checks it with store.CheckAdmission in the same transaction. It takes no profile lock
// and reads only the store and memory, so a caller may hold the registry's lock; errCatalogLoading says to try again once
// the engine has read the accounts' models.
func (a *AccountActions) admitModel(ctx context.Context, session store.Session, target admitTarget) (store.Admission, error) {
	snapshot, err := a.service.store.ProviderActivations(ctx)
	if err != nil {
		return store.Admission{}, err
	}
	pin, err := a.service.store.SessionAccountPin(ctx, session.ID)
	if err != nil {
		return store.Admission{}, err
	}
	return a.admission(ctx, a.cachedCatalog, snapshot, session.Room, session.Root, pin, target)
}

// Status uses the same decision with a read-only snapshot of the catalog.
func (a *AccountActions) admission(ctx context.Context, read func(context.Context) (accountCatalog, error), snapshot store.ProviderActivations, room contract.RoomID, root bool, pin contract.AccountID, target admitTarget) (store.Admission, error) {
	admission := store.Admission{Model: target.Model, Profile: target.Profile, Revision: snapshot.Revision}
	if target.Harness == contract.HarnessAgy {
		row, ok := snapshot.Providers[contract.ProviderAgy]
		if !ok || row.State == contract.ProviderActive && !snapshot.AgyServing {
			admission.Hold = contract.ProviderHoldAgyRetired
			return admission, nil
		}
	}
	r, err := a.resolve(ctx, read, snapshot, room, pin, target.Model.ID, target.Harness, func(string) contract.AccountProvider { return target.AccountProvider })
	if err != nil {
		return admission, err
	}
	switch {
	case r.hold != "":
		admission.Hold = r.hold
	case !r.governed:
	case r.row.State != contract.ProviderActive:
		admission.Hold = contract.ProviderHoldSwitching
	default:
		admission.Hold, err = a.packageHold(room, root, target.Harness, target.Agent)
		if err == nil && admission.Hold == "" {
			admission.Activation = r.row.Activation
		}
	}
	return admission, err
}

// Only a PiG session's own conversation loads package extensions in the box. A provider's conversation cannot run them.
func (a *AccountActions) packageHold(room contract.RoomID, root bool, harness contract.Harness, agent bool) (contract.ProviderHold, error) {
	if agent || harness == contract.HarnessAgy {
		return "", nil
	}
	has, err := a.service.addons.HasPackages(room, root)
	if has {
		return contract.ProviderHoldPiPackages, err
	}
	return "", err
}

// ModelPolicy is the credential policy of a session's model requests in room. bound is the activation the conversation was
// admitted on, from its binding and never from the request; nil for a box route with no binding. A model a governed provider
// serves goes to that provider's active account alone, and only from a conversation bound to its current activation: a
// request bound elsewhere or to nothing is refused, so a conversation never moves account. Other models keep the room's
// accounts, the owner's choice and the room's preference as before, with no governed provider's account among them.
func (a *AccountActions) ModelPolicy(session contract.SessionID, room contract.RoomID, bound *private.Activation) model.Policy {
	return func(ctx context.Context, id string) (model.Grant, *model.RouteError) {
		snapshot, err := a.service.store.ProviderActivations(ctx)
		if err != nil {
			return model.Grant{}, unavailableRoute()
		}
		pin, pinErr := a.service.store.SessionAccountPin(ctx, session)
		r, err := a.resolve(ctx, a.catalog, snapshot, room, pin, id, contract.HarnessPig, a.namedProvider)
		if err != nil {
			return model.Grant{}, unavailableRoute()
		}
		// Both bound and legacy routes pass here after the request body and
		// catalog are read. The owner-only LocalPolicy is not a session.
		if err := a.service.store.CheckTaskAdmission(ctx, session); errors.Is(err, store.ErrTaskEnded) {
			return model.Grant{}, &model.RouteError{Status: http.StatusConflict, Code: "task_ended", Message: err.Error()}
		} else if err != nil {
			return model.Grant{}, unavailableRoute()
		}
		if r.hold == contract.ProviderHoldAmbiguous {
			return model.Grant{}, ambiguousRoute()
		}
		if !r.governed {
			if bound != nil && bound.Account != "" {
				return model.Grant{}, &model.RouteError{Status: http.StatusConflict, Code: "activation_changed", Message: "This conversation's account no longer serves this model; it continues in a fresh conversation."}
			}
			return a.legacyGrant(ctx, session, room, snapshot, r.provider, id)
		}
		// The owner's choice decides a governed provider's work, so a choice that cannot be read refuses it.
		if pinErr != nil {
			return model.Grant{}, unavailableRoute()
		}
		if r.row.Account == "" || r.row.State != contract.ProviderActive && r.row.State != contract.ProviderDraining {
			return model.Grant{}, switchingRoute()
		}
		if bound == nil || bound.Account == "" {
			return model.Grant{}, &model.RouteError{Status: http.StatusConflict, Code: "unbound_conversation", Message: "This provider serves only conversations bound to its active account."}
		}
		if *bound != r.row.Activation {
			return model.Grant{}, &model.RouteError{Status: http.StatusConflict, Code: "activation_changed", Message: "The provider's account changed; this conversation continues in a fresh one."}
		}
		switch r.hold {
		case contract.ProviderHoldRoomDenied:
			return model.Grant{}, &model.RouteError{Status: http.StatusForbidden, Code: "account_forbidden", Message: "The provider's active account does not serve this room."}
		case contract.ProviderHoldPinConflict:
			return model.Grant{}, &model.RouteError{Status: http.StatusConflict, Code: "account_pinned", Message: "The owner chose another account of this provider for this session."}
		}
		// The bound activation keeps serving while its provider drains, so work already running can finish.
		return a.register(ctx, model.Grant{Eligible: []string{r.proxyID}}, []contract.AccountProvider{r.provider}, func(now store.ProviderActivations) bool {
			row := now.Providers[r.provider]
			return row.Activation == *bound && (row.State == contract.ProviderActive || row.State == contract.ProviderDraining)
		})
	}
}

// ConversationModel is the model route of a runtime conversation, bound by the engine when it opened the conversation's
// stream and checked by the api before each request: it serves only the binding's model, on its activation's account.
func (a *AccountActions) ConversationModel(proxy *model.Proxy, c private.Conversation, pin private.Pin) http.Handler {
	return proxy.Handler(string(c.Session), []string{c.Model.ID}, a.ModelPolicy(c.Session, c.Room, &c.Activation), nil, func(ctx context.Context) error {
		// Recorded beyond the request's lifetime, as the box route records it.
		go a.service.store.MarkTurnModelSent(context.WithoutCancel(ctx), c.Session, pin.Turn, time.Now())
		return nil
	})
}

// LocalPolicy is the owner's own route's: no room, no choice, no binding. A governed provider's model goes to its active
// account only while it is active, and its requests count among the ones a switch waits for.
func (a *AccountActions) LocalPolicy() model.Policy {
	return func(ctx context.Context, id string) (model.Grant, *model.RouteError) {
		snapshot, err := a.service.store.ProviderActivations(ctx)
		if err != nil {
			return model.Grant{}, unavailableRoute()
		}
		r, err := a.resolve(ctx, a.catalog, snapshot, "", "", id, contract.HarnessPig, a.namedProvider)
		if err != nil {
			return model.Grant{}, unavailableRoute()
		}
		if r.hold == contract.ProviderHoldAmbiguous {
			return model.Grant{}, ambiguousRoute()
		}
		if r.governed {
			if r.row.Account == "" || r.row.State != contract.ProviderActive {
				return model.Grant{}, switchingRoute()
			}
			return a.counted(ctx, snapshot, model.Grant{Eligible: []string{r.proxyID}})
		}
		ids, err := a.service.store.ServingAccountProxyIDs(ctx)
		if err != nil {
			return model.Grant{}, unavailableRoute()
		}
		if id == "" {
			// A request with no model, a model list, calls no provider.
			if len(ids) == 0 {
				return model.Grant{}, noAccountRoute()
			}
			return model.Grant{Eligible: ids}, nil
		}
		ids, err = a.ungoverned(ctx, snapshot, r.provider, ids)
		if err != nil {
			return model.Grant{}, unavailableRoute()
		}
		if len(ids) == 0 {
			return model.Grant{}, noAccountRoute()
		}
		return a.counted(ctx, snapshot, model.Grant{Eligible: ids})
	}
}

// legacyGrant is the policy a model no governed provider serves keeps: the room's accounts, the owner's choice and the
// room's preference, as the proxy has always chosen among them.
func (a *AccountActions) legacyGrant(ctx context.Context, session contract.SessionID, room contract.RoomID, snapshot store.ProviderActivations, provider contract.AccountProvider, id string) (model.Grant, *model.RouteError) {
	eligible, err := a.service.store.EligibleAccountProxyIDs(ctx, room)
	if err != nil {
		return model.Grant{}, unavailableRoute()
	}
	eligible, err = a.ungoverned(ctx, snapshot, provider, eligible)
	if err != nil {
		return model.Grant{}, unavailableRoute()
	}
	// A choice that cannot be read is Automatic: it must never fail the turn.
	pinned, err := a.service.store.SessionPinnedProxyID(ctx, session)
	if err != nil {
		pinned = ""
	}
	// So is a room preference that cannot be read.
	preferred, err := a.service.store.PreferredAccountProxyIDs(ctx, room)
	if err != nil {
		preferred = nil
	}
	grant, refusal := model.Static(eligible, pinned, preferred)(ctx, id)
	if refusal != nil {
		return grant, refusal
	}
	return a.counted(ctx, snapshot, grant)
}

// counted registers a request, granted under snapshot, on the providers of every credential it was granted, never on none:
// any of them may serve it. It keeps the request only while each of those providers' activations is still the one the grant
// read, and each credential still serves new work: one of a provider not governed, or a governed provider's active account.
func (a *AccountActions) counted(ctx context.Context, snapshot store.ProviderActivations, grant model.Grant) (model.Grant, *model.RouteError) {
	bindings, err := a.service.store.Accounts(ctx)
	if err != nil {
		return model.Grant{}, unavailableRoute()
	}
	bindings = slices.DeleteFunc(bindings, func(b private.AccountBinding) bool { return !slices.Contains(grant.Eligible, b.ProxyID) })
	var providers []contract.AccountProvider
	for _, binding := range bindings {
		if !slices.Contains(providers, binding.Account.Provider) {
			providers = append(providers, binding.Account.Provider)
		}
	}
	if len(providers) == 0 {
		return model.Grant{}, unavailableRoute()
	}
	return a.register(ctx, grant, providers, func(now store.ProviderActivations) bool {
		return !slices.ContainsFunc(bindings, func(binding private.AccountBinding) bool {
			read, wasGoverned := snapshot.Providers[binding.Account.Provider]
			row, governed := now.Providers[binding.Account.Provider]
			return governed != wasGoverned || row != read || governed && (row.Account != binding.Account.ID || row.State != contract.ProviderActive)
		})
	})
}

// register counts a granted request among its providers' running requests, then reads the activations again and keeps the
// grant only if serves still holds. A switch that ran between the policy's first read and the registration is seen by the
// second read; one that runs after the registration waits for the request or ends it.
func (a *AccountActions) register(ctx context.Context, grant model.Grant, providers []contract.AccountProvider, serves func(store.ProviderActivations) bool) (model.Grant, *model.RouteError) {
	flight, done := a.flights.start(ctx, providers...)
	now, err := a.service.store.ProviderActivations(ctx)
	if err != nil {
		done()
		return model.Grant{}, unavailableRoute()
	}
	if !serves(now) {
		done()
		return model.Grant{}, switchingRoute()
	}
	grant.Context, grant.Done = flight, done
	return grant, nil
}

// ungoverned keeps the credentials of providers with no activation, and only provider's when one is named, so a request
// the gate did not resolve to a governed provider can never reach one of its accounts.
func (a *AccountActions) ungoverned(ctx context.Context, snapshot store.ProviderActivations, provider contract.AccountProvider, ids []string) ([]string, error) {
	if len(snapshot.Providers) == 0 && provider == "" {
		return ids, nil
	}
	bindings, err := a.service.store.Accounts(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
		index := slices.IndexFunc(bindings, func(b private.AccountBinding) bool { return b.ProxyID == id })
		if index < 0 {
			return true
		}
		owner := bindings[index].Account.Provider
		_, governed := snapshot.Providers[owner]
		return governed || provider != "" && owner != provider
	}), nil
}

// CountedClients makes each request of a client made for credentials ids, such as a web search's, count among the running
// requests of its credentials' providers, so a switch waits for it and ends it. A provider that is switching refuses it.
func (a *AccountActions) CountedClients(clients func([]string) *http.Client) func([]string) *http.Client {
	return func(ids []string) *http.Client {
		client := clients(ids)
		client.Transport = countedTransport{base: client.Transport, actions: a, ids: ids}
		return client
	}
}

type countedTransport struct {
	base    http.RoundTripper
	actions *AccountActions
	ids     []string
}

func (t countedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	flight, done, err := t.actions.countIDs(r.Context(), t.ids)
	if err != nil {
		return nil, err
	}
	resp, err := t.base.RoundTrip(r.WithContext(flight))
	if err != nil {
		done()
		return nil, err
	}
	resp.Body = &doneBody{ReadCloser: resp.Body, done: done}
	return resp, nil
}

// doneBody ends a counted request when its body is closed.
type doneBody struct {
	io.ReadCloser
	once sync.Once
	done func()
}

func (b *doneBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.done)
	return err
}

// countIDs counts one use of credentials ids, such as a voice call's for as long as it lasts, as counted does a request's.
func (a *AccountActions) countIDs(ctx context.Context, ids []string) (context.Context, func(), error) {
	snapshot, err := a.service.store.ProviderActivations(ctx)
	if err != nil {
		return nil, nil, err
	}
	grant, refusal := a.counted(ctx, snapshot, model.Grant{Eligible: ids})
	if refusal != nil {
		return nil, nil, errors.New(refusal.Message)
	}
	return grant.Context, grant.Done, nil
}

func unavailableRoute() *model.RouteError {
	return &model.RouteError{Status: http.StatusServiceUnavailable, Code: "unavailable", Message: "The account policy could not be read."}
}

func noAccountRoute() *model.RouteError {
	return &model.RouteError{Status: http.StatusServiceUnavailable, Code: "no_account", Message: "No account is connected to Dyna."}
}

func switchingRoute() *model.RouteError {
	return &model.RouteError{Status: http.StatusServiceUnavailable, Code: "provider_switching", Message: "The provider's account is being switched; work resumes when the switch ends."}
}

func ambiguousRoute() *model.RouteError {
	return &model.RouteError{Status: http.StatusConflict, Code: "model_ambiguous", Message: "More than one provider serves this model; the owner names one in the profile's accountProvider."}
}

// providerFlights counts the requests running on each provider, so a switch can wait for them and then end them before it
// stops the old runtime.
type providerFlights struct {
	mu      sync.Mutex
	running map[contract.AccountProvider]map[*context.CancelFunc]struct{}
}

// start registers one request on providers. Its context ends when the request's does or a switch of one of them ends it;
// done removes it.
func (f *providerFlights) start(ctx context.Context, providers ...contract.AccountProvider) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.running == nil {
		f.running = map[contract.AccountProvider]map[*context.CancelFunc]struct{}{}
	}
	for _, provider := range providers {
		if f.running[provider] == nil {
			f.running[provider] = map[*context.CancelFunc]struct{}{}
		}
		f.running[provider][&cancel] = struct{}{}
	}
	return ctx, func() {
		cancel()
		f.mu.Lock()
		for _, provider := range providers {
			delete(f.running[provider], &cancel)
		}
		f.mu.Unlock()
	}
}

func (f *providerFlights) count(provider contract.AccountProvider) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.running[provider])
}

// end cancels every request running on provider.
func (f *providerFlights) end(provider contract.AccountProvider) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for cancel := range f.running[provider] {
		(*cancel)()
	}
}

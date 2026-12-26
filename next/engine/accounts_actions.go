package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/agylogin"
	"github.com/resident-labs/dyna/engine/approve"
	"github.com/resident-labs/dyna/engine/model"
	"github.com/resident-labs/dyna/engine/store"
)

var (
	errAccountAction    = errors.New("account action unavailable")
	errAccountMissing   = errors.New("account not found")
	errAccountSignedOut = errors.New("account is signed out; sign in again")
	errVibeLimits       = errors.New("a Vibe account has no room limits")
	errAgyLimits        = errors.New("an Antigravity account has no room limits")
	errAgyBusy          = errors.New("another Antigravity account operation is running")
	errAccountActive    = errors.New("this is its provider's active account, or one a switch is using: activate another account first")
)

type accountActionResult struct {
	connect  contract.AccountsConnectResponse
	key      contract.AccountsSetKeyResponse
	imported contract.AccountsImportOAuthResponse
	err      error
}

type AccountActions struct {
	service     *Service
	connections *model.Connections
	quotas      *model.Quotas
	agy         *agylogin.Logins
	removeMu    sync.Mutex

	// credentials reads the proxy's credentials: the connections' unless a test replaces it.
	credentials func(context.Context) ([]model.Credential, error)
	// runtimes starts and stops governed providers' runtimes; flights counts and ends their model requests.
	runtimes            ProviderRuntimes
	legacyFixture       bool // Only tests and dyna-webdev, which have no provider accounts, admit unbound turns.
	activationHarnesses []contract.Harness
	flights             providerFlights
	// switchMu runs one account switch at a time; switchWait bounds how long it lets running work settle (5 minutes), and
	// switchPoll is how often it looks. Tests shorten them.
	switchMu               sync.Mutex
	switchWait, switchPoll time.Duration
	quotaPending           map[contract.AccountProvider]quotaWait // only used by RunQuotaTransfers
	healMu                 sync.Mutex
	healing                map[contract.AccountProvider]*runtimeRecovery
	healWG                 sync.WaitGroup
	// models is each credential's models as the proxy listed them at modelsAt; loading is set while a background read runs.
	modelsMu sync.Mutex
	models   map[string][]string
	modelsAt time.Time
	loading  *catalogLoad
}

// A service owns the gate even when it has no model proxy, as in webdev.
func newAccountActions(s *Service) *AccountActions {
	return &AccountActions{service: s, credentials: func(context.Context) ([]model.Credential, error) {
		return nil, errors.New("the model proxy is not available")
	}}
}

// ConfigureAccounts connects the service's account gate to its proxy before startup.
func (s *Service) ConfigureAccounts(connections *model.Connections, quotas *model.Quotas) *AccountActions {
	a := s.providerGate
	a.connections, a.quotas = connections, quotas
	if connections != nil {
		a.credentials = connections.Credentials
	}
	return a
}

// SetAgyLogin turns on adding Antigravity accounts, which have no model proxy behind them.
func (a *AccountActions) SetAgyLogin(logins *agylogin.Logins) { a.agy = logins }

func (a *AccountActions) Entry() approve.Entry {
	return approve.Entry{
		Global:    true,
		Ephemeral: true,
		Scope:     contract.ScopeAdmin,
		Class:     func(contract.OpArgs, contract.Principal) contract.Class { return contract.ClassOwner },
		Card: func(_ context.Context, args contract.OpArgs, _ contract.Principal) contract.Card {
			name := "Account action"
			switch args.(contract.AccountsActionArgs).Action {
			case contract.AccountActionConnect:
				name = "Start account connection"
			case contract.AccountActionReconnect:
				name = "Reconnect account"
			case contract.AccountActionCallback:
				name = "Complete account authorization"
			case contract.AccountActionCancel:
				name = "Cancel account connection"
			case contract.AccountActionComplete:
				name = "Check account connection"
			case contract.AccountActionImportOAuth:
				name = "Import account sign-in"
			case contract.AccountActionSetKey:
				name = "Save account key"
			case contract.AccountActionRemove:
				name = "Remove account"
			case contract.AccountActionSetLimits:
				name = "Set account room limits"
			case contract.AccountActionRename:
				name = "Rename account"
			case contract.AccountActionResume:
				name = "Try account again"
			}
			return contract.Card{Title: name, Target: contract.Target{Kind: contract.TargetAccount}}
		},
		Check: func(context.Context, contract.OpArgs, contract.Principal) error { return nil },
		Execute: func(context.Context, contract.OpID, contract.OpArgs, contract.Principal) contract.OpResult {
			return contract.OpResult{Error: "account action interrupted", Cause: contract.CauseInterrupted}
		},
		Decode: func(raw json.RawMessage) (contract.OpArgs, error) {
			var args contract.AccountsActionArgs
			err := json.Unmarshal(raw, &args)
			return args, err
		},
	}
}

func (s *AccountActions) runAccountAction(ctx context.Context, caller contract.Principal, kind contract.AccountAction, account contract.AccountID, run func(context.Context) accountActionResult) (accountActionResult, *contract.Error) {
	if caller.Kind != contract.PrincipalOwner {
		return accountActionResult{}, &contract.Error{Code: contract.ErrForbidden, Message: "forbidden"}
	}
	resultCh := make(chan accountActionResult, 1)
	op, err := s.service.approvals.SubmitEphemeral(ctx, caller, contract.Operation{Args: contract.AccountsActionArgs{Action: kind, Account: account}}, func(ctx context.Context) contract.OpResult {
		result := run(ctx)
		resultCh <- result
		if result.err != nil {
			return contract.OpResult{Error: "account action failed"}
		}
		return contract.OpResult{}
	})
	if err != nil {
		return accountActionResult{}, &contract.Error{Code: contract.ErrUnavailable, Message: "account action unavailable"}
	}
	if op.State == contract.OpFailed {
		select {
		case result := <-resultCh:
			if errors.Is(result.err, model.ErrReconnectUnavailable) {
				return accountActionResult{}, &contract.Error{Code: contract.ErrReconnectUnavailable, Message: "reconnect unavailable"}
			}
			if errors.Is(result.err, model.ErrModelsUnavailable) {
				return accountActionResult{}, &contract.Error{Code: contract.ErrModelsUnavailable, Message: "provider lists no models"}
			}
			if errors.Is(result.err, store.ErrRoomDeleting) {
				return accountActionResult{}, failure(result.err)
			}
			if errors.Is(result.err, store.ErrPreferUnserved) {
				return accountActionResult{}, invalid(result.err.Error())
			}
			if errors.Is(result.err, agylogin.ErrNoProgram) || errors.Is(result.err, agylogin.ErrLink) {
				return accountActionResult{}, &contract.Error{Code: contract.ErrUnavailable, Message: result.err.Error()}
			}
			if errors.Is(result.err, agylogin.ErrPaste) || errors.Is(result.err, errAgyLimits) || errors.Is(result.err, errVibeLimits) {
				return accountActionResult{}, invalid(result.err.Error())
			}
			if errors.Is(result.err, agylogin.ErrNoAttempt) {
				return accountActionResult{}, &contract.Error{Code: contract.ErrNotFound, Message: result.err.Error()}
			}
			if errors.Is(result.err, store.ErrRefreshBusy) || errors.Is(result.err, store.ErrRefreshHandoff) || errors.Is(result.err, errAgyBusy) || errors.Is(result.err, errAccountActive) || errors.Is(result.err, errAccountSignedOut) {
				return accountActionResult{}, &contract.Error{Code: contract.ErrConflict, Message: result.err.Error()}
			}
			if errors.Is(result.err, errAccountMissing) {
				return accountActionResult{}, &contract.Error{Code: contract.ErrNotFound, Message: "account not found"}
			}
		default:
		}
		return accountActionResult{}, &contract.Error{Code: contract.ErrUnavailable, Message: "account action failed"}
	}
	select {
	case result := <-resultCh:
		if result.err != nil {
			return accountActionResult{}, &contract.Error{Code: contract.ErrUnavailable, Message: "account action failed"}
		}
		return result, nil
	case <-ctx.Done():
		return accountActionResult{}, &contract.Error{Code: contract.ErrUnavailable, Message: "account action unavailable"}
	}
}

func (s *AccountActions) AccountsList(ctx context.Context, caller contract.Principal, _ contract.AccountsListRequest) (contract.AccountsListResponse, *contract.Error) {
	bindings, err := s.service.store.Accounts(ctx)
	if err != nil {
		return contract.AccountsListResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable"}
	}
	accounts := make([]contract.Account, len(bindings))
	credentials, err := s.credentials(ctx)
	byID := make(map[string]model.Credential, len(credentials))
	for _, credential := range credentials {
		if credential.State == model.CredentialUnknown {
			credential.State = s.quotas.ObservedState(credential.Index)
		}
		byID[credential.ID] = credential
	}
	for i, binding := range bindings {
		credential := byID[binding.ProxyID]
		accounts[i] = binding.Account
		accounts[i].Models, accounts[i].RenewalError = credential.Models, credential.RenewalError.Contract()
		accounts[i].LimitedUntil, accounts[i].PauseReason = credential.LimitedUntil, credential.PauseReason
		if err == nil {
			switch credential.State {
			case model.CredentialConnected:
				accounts[i].State = contract.AccountConnected
			case model.CredentialSignInNeeded:
				accounts[i].State, accounts[i].Reason, accounts[i].SignInBy = contract.AccountSignInNeeded, contract.AccountSignInRejected, credential.SignInBy
			case model.CredentialExpired:
				accounts[i].State, accounts[i].Reason = contract.AccountSignInExpired, contract.AccountSignInRejected
			case model.CredentialFailed:
				accounts[i].State, accounts[i].Reason = contract.AccountFailedState, contract.AccountProxyFailed
			case "":
				accounts[i].State, accounts[i].Reason = contract.AccountFailedState, contract.AccountCredentialMissing
			}
		}
	}
	activations, err := s.service.store.ProviderActivations(ctx)
	if err != nil {
		return contract.AccountsListResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable"}
	}
	limits, err := s.service.store.ACPLimits(ctx, time.Now())
	if err != nil {
		return contract.AccountsListResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable"}
	}
	providers := model.AccountProviders(credentials)
	if s.agy != nil {
		added, err := s.service.store.AgyAccounts(ctx)
		if err != nil {
			return contract.AccountsListResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable"}
		}
		for _, account := range added {
			listed := contract.Account{ID: account.ID, Provider: contract.ProviderAgy, Label: account.Label, Rooms: []contract.RoomID{}, Preferred: []contract.RoomID{}, State: contract.AccountConnected}
			listed.Active = activations.Providers[contract.ProviderAgy].Serving() && account.ID == activations.Providers[contract.ProviderAgy].Account
			// A row whose token file is missing, which a crash between the two leaves, is listed as needing a sign-in and can be removed.
			if _, err := os.Stat(s.service.layout.HostAgyToken(string(account.ID))); err != nil {
				listed.State, listed.Reason = contract.AccountSignInExpired, contract.AccountCredentialMissing
			} else if limit, ok := limits[account.ID]; ok {
				listed.LimitedUntil, listed.PauseReason = &limit.Until, "quota_reached"
			} else if listed.Active {
				if limit, ok := limits["main"]; ok {
					listed.LimitedUntil, listed.PauseReason = &limit.Until, "quota_reached"
				}
			}
			accounts = append(accounts, listed)
		}
		providers = append(providers, contract.AccountProviderInfo{ID: contract.ProviderAgy, DisplayName: "Antigravity", ConnectMethod: contract.ConnectOAuth, ConnectFlow: contract.ConnectFlowCode})
	}
	vibe, err := s.service.store.VibeAccounts(ctx)
	if err != nil {
		return contract.AccountsListResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "accounts unavailable"}
	}
	row := activations.Providers[contract.ProviderVibe]
	for _, account := range vibe {
		listed := contract.Account{ID: account.ID, Label: account.Label, Provider: contract.ProviderVibe, State: contract.AccountConnected, Rooms: []contract.RoomID{}, Preferred: []contract.RoomID{}, Active: row.Serving() && row.Account == account.ID}
		if !s.service.vibeSignedIn(account.ID) {
			listed.State, listed.Reason = contract.AccountSignInExpired, contract.AccountCredentialMissing
		} else if limit, ok := limits[account.ID]; ok {
			listed.LimitedUntil, listed.PauseReason = &limit.Until, "quota_reached"
		}
		accounts = append(accounts, listed)
	}
	out := contract.AccountsListResponse{Accounts: accounts, Providers: providers}
	for _, row := range activations.Providers {
		out.Activations = append(out.Activations, contract.ProviderActivation{Provider: row.Provider, Account: row.Account, State: row.State, Target: row.Attempt.Account, Detail: row.Detail})
	}
	slices.SortFunc(out.Activations, func(a, b contract.ProviderActivation) int {
		return strings.Compare(string(a.Provider), string(b.Provider))
	})
	return out, nil
}

func (s *AccountActions) AccountsConnect(ctx context.Context, caller contract.Principal, req contract.AccountsConnectRequest) (contract.AccountsConnectResponse, *contract.Error) {
	if req.Provider == contract.ProviderVibe {
		return contract.AccountsConnectResponse{}, invalid("use dyna vibe import for an existing Vibe sign-in")
	}
	label, ok := model.CleanAccountLabel(req.Label)
	if !ok {
		return contract.AccountsConnectResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "invalid account label"}
	}
	req.Label = label
	result, problem := s.runAccountAction(ctx, caller, contract.AccountActionConnect, "", func(ctx context.Context) accountActionResult {
		if req.Provider == contract.ProviderAgy {
			if s.agy == nil {
				return accountActionResult{err: errAccountAction}
			}
			started, err := s.agy.Start(label)
			return accountActionResult{connect: contract.AccountsConnectResponse{Attempt: started.Attempt, Flow: contract.ConnectFlowCode, Link: started.Link, ExpiresAt: started.Expires}, err: err}
		}
		out, err := s.connections.Start(ctx, req)
		return accountActionResult{connect: out, err: err}
	})
	return result.connect, problem
}

func (s *AccountActions) AccountsReconnect(ctx context.Context, caller contract.Principal, req contract.AccountsReconnectRequest) (contract.AccountsReconnectResponse, *contract.Error) {
	result, problem := s.runAccountAction(ctx, caller, contract.AccountActionReconnect, req.AccountID, func(ctx context.Context) accountActionResult {
		s.removeMu.Lock()
		defer s.removeMu.Unlock()
		bindings, err := s.service.store.Accounts(ctx)
		if err != nil {
			return accountActionResult{err: err}
		}
		for _, binding := range bindings {
			if binding.Account.ID == req.AccountID {
				out, err := s.connections.Reconnect(ctx, req.AccountID, binding.ProxyID, binding.Account.Provider)
				return accountActionResult{connect: out, err: err}
			}
		}
		return accountActionResult{err: errAccountAction}
	})
	return contract.AccountsReconnectResponse(result.connect), problem
}

func (s *AccountActions) AccountsRemove(ctx context.Context, caller contract.Principal, req contract.AccountsRemoveRequest) (contract.AccountsRemoveResponse, *contract.Error) {
	_, problem := s.runAccountAction(ctx, caller, contract.AccountActionRemove, req.AccountID, func(ctx context.Context) accountActionResult {
		s.removeMu.Lock()
		defer s.removeMu.Unlock()
		activations, err := s.service.store.ProviderActivations(ctx)
		if err != nil {
			return accountActionResult{err: err}
		}
		agy, err := s.service.store.AgyAccountExists(ctx, req.AccountID)
		if err != nil {
			return accountActionResult{err: err}
		}
		if agy {
			end, ok := s.service.AgyExclusive()
			if !ok {
				return accountActionResult{err: errAgyBusy}
			}
			defer end()
		}
		for _, row := range activations.Providers {
			if row.Account != req.AccountID && row.Attempt.Account != req.AccountID && row.Live.Account != req.AccountID {
				continue
			}
			// Only isolated providers have no legacy fallback when their route disappears.
			isolated := row.Provider == contract.ProviderVibe || row.Provider == contract.ProviderAgy
			if !req.StopLast || !isolated || row.Account != req.AccountID || row.Attempt.Account != "" || s.runtimes == nil || !s.switchMu.TryLock() {
				return accountActionResult{err: errAccountActive}
			}
			defer s.switchMu.Unlock()
			if err := s.stopLastAccount(ctx, row); err != nil {
				return accountActionResult{err: err}
			}
			ctx = context.WithoutCancel(ctx)
		}
		if agy {
			return accountActionResult{err: s.removeAgy(ctx, req.AccountID)}
		}
		if added, err := s.service.store.VibeAccountExists(ctx, req.AccountID); err != nil || added {
			if err == nil {
				err = s.removeVibe(ctx, req.AccountID)
			}
			return accountActionResult{err: err}
		}
		s.connections.CancelReconnect(req.AccountID)
		id, err := s.service.store.AccountProxyID(ctx, req.AccountID)
		if err == nil {
			err = s.connections.RemoveCredential(ctx, id)
		}
		if err == nil {
			s.quotas.Clear()
			err = s.service.store.RemoveAccount(ctx, req.AccountID)
		}
		return accountActionResult{err: err}
	})
	return contract.AccountsRemoveResponse{}, problem
}

func (s *AccountActions) AccountsSetKey(ctx context.Context, caller contract.Principal, req contract.AccountsSetKeyRequest) (contract.AccountsSetKeyResponse, *contract.Error) {
	if req.Provider == contract.ProviderVibe {
		return contract.AccountsSetKeyResponse{}, invalid("use dyna vibe import for an existing Vibe sign-in")
	}
	label, ok := model.CleanAccountLabel(req.Label)
	if !ok || strings.TrimSpace(req.Key) == "" || len(req.Key) > 4096 {
		return contract.AccountsSetKeyResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "invalid account input"}
	}
	req.Label = label
	if req.Provider == "" && !model.ValidNewProvider(req.DisplayName, req.BaseURL) {
		return contract.AccountsSetKeyResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "invalid provider"}
	}
	result, problem := s.runAccountAction(ctx, caller, contract.AccountActionSetKey, "", func(ctx context.Context) accountActionResult {
		out, err := s.connections.SetKey(ctx, req)
		return accountActionResult{key: out, err: err}
	})
	return result.key, problem
}

func (s *AccountActions) AccountsConnectCallback(ctx context.Context, caller contract.Principal, req contract.AccountsConnectCallbackRequest) (contract.AccountsConnectCallbackResponse, *contract.Error) {
	_, problem := s.runAccountAction(ctx, caller, contract.AccountActionCallback, "", func(ctx context.Context) accountActionResult {
		if s.agy != nil && s.agy.Owns(req.Attempt) {
			return accountActionResult{err: s.agy.Paste(req.Attempt, req.RedirectURL)}
		}
		return accountActionResult{err: s.connections.Callback(ctx, req)}
	})
	return contract.AccountsConnectCallbackResponse{}, problem
}

// CompleteOAuth commits a private proxy completion without a browser request.
func (s *AccountActions) CompleteOAuth(ctx context.Context, completed model.OAuthCompletion) error {
	s.removeMu.Lock()
	defer s.removeMu.Unlock()
	return s.connections.Complete(ctx, completed, func(commit func() error) error {
		_, problem := s.runAccountAction(ctx, contract.Principal{Kind: contract.PrincipalOwner}, contract.AccountActionComplete, "", func(context.Context) accountActionResult { return accountActionResult{err: commit()} })
		if problem != nil {
			return errAccountAction
		}
		return nil
	})
}

// AccountsConnectCancel ends the engine side of a sign-in: an Antigravity one is a process, which is killed and its folder deleted before this returns. The proxy flows keep no process, so the page's own cancel is enough for them and an attempt that is not the Antigravity one is not found.
func (s *AccountActions) AccountsConnectCancel(ctx context.Context, caller contract.Principal, req contract.AccountsConnectCancelRequest) (contract.AccountsConnectCancelResponse, *contract.Error) {
	_, problem := s.runAccountAction(ctx, caller, contract.AccountActionCancel, "", func(context.Context) accountActionResult {
		if s.agy == nil || !s.agy.Owns(req.Attempt) {
			return accountActionResult{err: agylogin.ErrNoAttempt}
		}
		return accountActionResult{err: s.agy.Cancel(req.Attempt)}
	})
	return contract.AccountsConnectCancelResponse{}, problem
}

func (s *AccountActions) AccountsConnectStatus(ctx context.Context, caller contract.Principal, req contract.AccountsConnectStatusRequest) (contract.AccountsConnectStatusResponse, *contract.Error) {
	if s.agy != nil && s.agy.Owns(req.Attempt) {
		if caller.Kind != contract.PrincipalOwner {
			return contract.AccountsConnectStatusResponse{}, &contract.Error{Code: contract.ErrForbidden, Message: "forbidden"}
		}
		status, account, err := s.agy.Status(req.Attempt)
		if err != nil {
			return contract.AccountsConnectStatusResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: err.Error()}
		}
		return contract.AccountsConnectStatusResponse{Status: status, AccountID: account}, nil
	}
	s.removeMu.Lock()
	defer s.removeMu.Unlock()
	out, err := s.connections.Status(ctx, req, func(commit func() error) error {
		_, problem := s.runAccountAction(ctx, caller, contract.AccountActionComplete, "", func(context.Context) accountActionResult {
			return accountActionResult{err: commit()}
		})
		if problem != nil {
			return errAccountAction
		}
		return nil
	})
	if err != nil {
		return contract.AccountsConnectStatusResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "account connection unavailable"}
	}
	return out, nil
}

func (s *AccountActions) AccountsSetLimits(ctx context.Context, caller contract.Principal, req contract.AccountsSetLimitsRequest) (contract.AccountsSetLimitsResponse, *contract.Error) {
	_, problem := s.runAccountAction(ctx, caller, contract.AccountActionSetLimits, req.AccountID, func(ctx context.Context) accountActionResult {
		s.removeMu.Lock()
		defer s.removeMu.Unlock()
		if added, err := s.service.store.AgyAccountExists(ctx, req.AccountID); err != nil || added {
			if err == nil {
				err = errAgyLimits
			}
			return accountActionResult{err: err}
		}
		if added, err := s.service.store.VibeAccountExists(ctx, req.AccountID); err != nil || added {
			if err == nil {
				err = errVibeLimits
			}
			return accountActionResult{err: err}
		}
		return accountActionResult{err: s.service.store.SetAccountRooms(ctx, req.AccountID, req.Rooms, req.Preferred)}
	})
	return contract.AccountsSetLimitsResponse{}, problem
}

// AccountsRename changes only the label in the store. The proxy never sees a label,
// and accounts.quota reads it fresh, so no credential or usage cache changes.
func (s *AccountActions) AccountsRename(ctx context.Context, caller contract.Principal, req contract.AccountsRenameRequest) (contract.AccountsRenameResponse, *contract.Error) {
	label, ok := model.CleanAccountLabel(req.Label)
	if !ok {
		return contract.AccountsRenameResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "invalid account label"}
	}
	_, problem := s.runAccountAction(ctx, caller, contract.AccountActionRename, req.AccountID, func(ctx context.Context) accountActionResult {
		rename := s.service.store.RenameAccount
		if added, err := s.service.store.AgyAccountExists(ctx, req.AccountID); err != nil {
			return accountActionResult{err: err}
		} else if added {
			rename = s.service.store.RenameAgyAccount
		} else if added, err := s.service.store.VibeAccountExists(ctx, req.AccountID); err != nil {
			return accountActionResult{err: err}
		} else if added {
			rename = s.service.store.RenameVibeAccount
		}
		err := rename(ctx, req.AccountID, label)
		if errors.Is(err, store.ErrNotFound) {
			err = errAccountMissing
		}
		return accountActionResult{err: err}
	})
	return contract.AccountsRenameResponse{}, problem
}

// AccountsResume clears a remembered quota limit, cooldown, or cached spent usage reading
// without changing the account's sign-in or room preferences. Signed-out accounts must reconnect instead.
func (s *AccountActions) AccountsResume(ctx context.Context, caller contract.Principal, req contract.AccountsResumeRequest) (contract.AccountsResumeResponse, *contract.Error) {
	_, problem := s.runAccountAction(ctx, caller, contract.AccountActionResume, req.AccountID, func(ctx context.Context) accountActionResult {
		s.removeMu.Lock()
		defer s.removeMu.Unlock()
		if added, err := s.service.store.AgyAccountExists(ctx, req.AccountID); err != nil || added {
			if err != nil {
				return accountActionResult{err: err}
			}
			if _, err := os.Stat(s.service.layout.HostAgyToken(string(req.AccountID))); err != nil {
				return accountActionResult{err: errAccountSignedOut}
			}
			err := s.service.store.ClearACPLimit(ctx, req.AccountID, time.Now())
			if err == nil && s.agy != nil {
				s.agy.ClearUsageCache(req.AccountID)
			}
			return accountActionResult{err: err}
		}
		if added, err := s.service.store.VibeAccountExists(ctx, req.AccountID); err != nil {
			return accountActionResult{err: err}
		} else if added {
			if !s.service.vibeSignedIn(req.AccountID) {
				return accountActionResult{err: errAccountSignedOut}
			}
			return accountActionResult{err: s.service.store.ClearACPLimit(ctx, req.AccountID, time.Now())}
		}
		proxyID, err := s.service.store.AccountProxyID(ctx, req.AccountID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				err = errAccountMissing
			}
			return accountActionResult{err: err}
		}
		if credentials, err := s.credentials(ctx); err == nil {
			for _, cred := range credentials {
				if cred.ID != proxyID {
					continue
				}
				state := cred.State
				if state == model.CredentialUnknown {
					state = s.quotas.ObservedState(cred.Index)
				}
				if state == model.CredentialExpired {
					return accountActionResult{err: errAccountSignedOut}
				}
				break
			}
		}
		if err := s.connections.ResumeCredential(ctx, proxyID); err != nil {
			return accountActionResult{err: err}
		}
		s.quotas.ClearAccount(req.AccountID)
		return accountActionResult{err: s.service.store.ResumeAccountRetries(ctx, req.AccountID, time.Now())}
	})
	return contract.AccountsResumeResponse{}, problem
}

func (s *AccountActions) AccountsImportOAuth(ctx context.Context, caller contract.Principal, req contract.AccountsImportOAuthRequest) (contract.AccountsImportOAuthResponse, *contract.Error) {
	label, labelOK := model.CleanAccountLabel(req.Label)
	if _, ok := model.ImportOAuthProxyProvider(req.Provider); !ok || !labelOK || req.ExpiresAt.Unix() <= 0 || len(req.Credential) == 0 || len(req.Credential) > 16384 {
		return contract.AccountsImportOAuthResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "invalid account input"}
	}
	req.Label = label
	result, problem := s.runAccountAction(ctx, caller, contract.AccountActionImportOAuth, "", func(ctx context.Context) accountActionResult {
		out, err := s.connections.ImportOAuth(ctx, req)
		return accountActionResult{imported: out, err: err}
	})
	return result.imported, problem
}

// PublishAgy is how a new Antigravity account comes to exist: its row, then install (the token file's rename), as one step under removeMu,
// the lock Remove runs under, so a Remove sees the account whole or not at all. A failed install takes the row back. A crash between the
// two leaves a listed account with no sign-in, which the owner can remove.
func (s *AccountActions) PublishAgy(ctx context.Context, id contract.AccountID, label string, install func() error) error {
	s.removeMu.Lock()
	defer s.removeMu.Unlock()
	if err := s.service.store.AddAgyAccount(ctx, id, label, time.Now()); err != nil {
		return err
	}
	if err := install(); err != nil {
		s.service.store.RemoveAgyAccount(ctx, id)
		return err
	}
	return nil
}

// AgyQuotas reads usage for added Antigravity accounts via `agy usage --json` (5-min cached, serialized).
// Only a fresh reading after the meter has had time to catch up can lift a hold.
func (s *AccountActions) AgyQuotas(ctx context.Context) []contract.AccountUsage {
	if s.agy == nil {
		return nil
	}
	accounts, err := s.service.store.AgyAccounts(ctx)
	if err != nil || len(accounts) == 0 {
		return nil
	}
	activations, _ := s.service.store.ProviderActivations(ctx)
	now := s.service.now()
	limits, _ := s.service.store.ACPLimits(ctx, now)
	var out []contract.AccountUsage
	for _, account := range accounts {
		usage, ok, fresh := s.agy.ReadUsage(ctx, account.ID)
		if !ok {
			continue
		}
		usage.Label = account.Label
		usage.Active = activations.Providers[contract.ProviderAgy].Serving() && account.ID == activations.Providers[contract.ProviderAgy].Account
		if limit, limited := limits[account.ID]; limited && fresh && usage.Cause == contract.UsageOK && !now.Before(limit.LastDenial.Add(agyRecoveryGrace)) {
			if _, available := agylogin.GeminiQuota(usage.Windows, now); available {
				_ = s.service.store.RecoverAgyLimit(ctx, account.ID, limit, now)
			}
		}
		out = append(out, usage)
	}
	return out
}

// removeAgy deletes an added Antigravity account: its token file, then its row. A missing file is not an error.
func (s *AccountActions) removeAgy(ctx context.Context, id contract.AccountID) error {
	if err := os.Remove(s.service.layout.HostAgyToken(string(id))); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if s.agy != nil {
		s.agy.ClearUsageCache(id)
	}
	if err := s.service.store.RemoveAgyAccount(ctx, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return errAccountMissing
		}
		return err
	}
	return nil
}

// The caller holds removeMu and switchMu. Fence requests and dispatch together,
// as for an idle refresh. After the fence, retrying removal can finish a stopped runtime.
func (s *AccountActions) stopLastAccount(ctx context.Context, row store.ProviderActivation) error {
	s.flights.mu.Lock()
	if len(s.flights.running[row.Provider]) != 0 {
		s.flights.mu.Unlock()
		return store.ErrRefreshBusy
	}
	st := s.service.store
	err := st.HoldLastAccount(ctx, row.Activation, s.service.now())
	s.flights.mu.Unlock()
	if errors.Is(err, store.ErrSwitchLost) {
		return errAccountActive
	}
	if err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	if row.Live.Account != "" {
		if err := s.stopLive(ctx, row.Live, s.runtimes.StopPublished); err != nil {
			return err
		}
	}
	return st.ForgetStoppedAccount(ctx, row.Activation, s.service.now())
}

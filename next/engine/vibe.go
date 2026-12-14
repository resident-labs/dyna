package engine

import (
	"context"
	"os"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// ACP identities are fixed by the harness. Never discover them by asking the
// proxy which accounts happen to advertise the same model name.
func acpProvider(h contract.Harness) contract.AccountProvider {
	switch h {
	case contract.HarnessAgy:
		return contract.ProviderAgy
	case contract.HarnessVibe:
		return contract.ProviderVibe
	default:
		return ""
	}
}

func (s *Service) vibeAvailable(ctx context.Context) bool {
	snapshot, err := s.store.ProviderActivations(ctx)
	return err == nil && snapshot.Providers[contract.ProviderVibe].Serving()
}

func (s *Service) vibeSignedIn(id contract.AccountID) bool {
	return provider.CheckVibeSignIn(s.layout.HostVibeToken(string(id))) == nil
}

func (a *AccountActions) acpAccounts(ctx context.Context, provider contract.AccountProvider) ([]private.AccountBinding, error) {
	read := a.service.store.AgyAccounts
	if provider == contract.ProviderVibe {
		read = a.service.store.VibeAccounts
	}
	accounts, err := read(ctx)
	if err != nil {
		return nil, err
	}
	bindings := make([]private.AccountBinding, len(accounts))
	for i, account := range accounts {
		bindings[i].Account = contract.Account{ID: account.ID, Label: account.Label, Provider: provider}
	}
	return bindings, nil
}

// Called with removeMu held after checking all published, live and pending
// activations. An unknown ID is never used to construct a filesystem path.
func (a *AccountActions) removeVibe(ctx context.Context, id contract.AccountID) error {
	if err := os.RemoveAll(a.service.layout.HostVibeToken(string(id))); err != nil {
		return err
	}
	return a.service.store.RemoveVibeAccount(ctx, id)
}

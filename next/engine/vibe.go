package engine

import (
	"context"
	"os"
	"path/filepath"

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

// Import owns credential validation. Here we only check that the private
// sign-in still exists, including after an interrupted publication/removal.
func (s *Service) vibeSignedIn(id contract.AccountID) bool {
	dir := s.layout.HostVibeToken(string(id))
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return false
	}
	for _, name := range []string{".env", "auth_mechanism.json"} {
		if info, err := os.Lstat(filepath.Join(dir, name)); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() == 0 {
			return false
		}
	}
	return true
}

func (a *AccountActions) acpAccounts(ctx context.Context, provider contract.AccountProvider) ([]private.AccountBinding, error) {
	var bindings []private.AccountBinding
	if provider == contract.ProviderVibe {
		accounts, err := a.service.store.VibeAccounts(ctx)
		if err != nil {
			return nil, err
		}
		for _, account := range accounts {
			bindings = append(bindings, private.AccountBinding{Account: contract.Account{ID: account.ID, Label: account.Label, Provider: provider}})
		}
	} else {
		accounts, err := a.service.store.AgyAccounts(ctx)
		if err != nil {
			return nil, err
		}
		for _, account := range accounts {
			bindings = append(bindings, private.AccountBinding{Account: contract.Account{ID: account.ID, Label: account.Label, Provider: provider}})
		}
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

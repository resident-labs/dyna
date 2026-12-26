package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// HoldLastAccount fences dispatch before stopping an idle isolated runtime. A held
// route with no switch target survives a restart without launching a replacement.
func (s *Store) HoldLastAccount(ctx context.Context, current private.Activation, now time.Time) error {
	if !s.dispatchMu.TryRLock() {
		return ErrRefreshBusy
	}
	defer s.dispatchMu.RUnlock()
	if s.draining {
		return context.Canceled
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		if err := checkRefreshWork(ctx, tx, current.Provider, now); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE provider_activations SET state=?1,detail='Account removal interrupted; retry removal or activate again',updated_at=?2
 WHERE provider=?3 AND account=?4 AND generation=?5 AND target='' AND state IN (?1,?6)
 AND ((provider='vibe' AND (SELECT count(*) FROM vibe_accounts)=1 AND account IN (SELECT id FROM vibe_accounts))
 OR (provider='agy' AND (SELECT count(*) FROM agy_accounts)=1 AND account IN (SELECT id FROM agy_accounts)))`,
			contract.ProviderHeld, now.UnixMilli(), current.Provider, current.Account, current.Generation, contract.ProviderActive)
		if err := noRows(result, err, ErrSwitchLost); err != nil {
			return err
		}
		_, err = bumpActivation(ctx, tx, false)
		return err
	})
}

// ForgetStoppedAccount drops only the stopped generation. Never reset the generation sequence.
func (s *Store) ForgetStoppedAccount(ctx context.Context, current private.Activation, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `DELETE FROM provider_activations WHERE provider=? AND account=? AND generation=? AND state=? AND live_account='' AND target=''`, current.Provider, current.Account, current.Generation, contract.ProviderHeld)
		if err := noRows(result, err, ErrSwitchLost); err != nil {
			return err
		}
		// No later switch can find this generation to release its parked inputs.
		if err := releaseModelRetries(ctx, tx, now, true, &current.Generation); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM runtime_workers WHERE provider=? AND account=? AND activation=?", current.Provider, current.Account, current.Generation); err != nil {
			return err
		}
		_, err = bumpActivation(ctx, tx, false)
		return err
	})
}

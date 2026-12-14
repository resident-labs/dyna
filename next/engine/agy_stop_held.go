package engine

import (
	"context"

	"github.com/resident-labs/dyna/contract"
)

// AgyStopHeld lets the owner recover compute after the engine lost its
// in-memory boot proof. Strict inventory can block even MachineID until the
// old runtime is gone, so use only the durable record and local supervisor.
func (a *AccountActions) AgyStopHeld(ctx context.Context, caller contract.Principal, req contract.AgyStopHeldRequest) (contract.AgyStopHeldResponse, *contract.Error) {
	var out contract.AgyStopHeldResponse
	if caller.Kind != contract.PrincipalOwner {
		return out, forbidden()
	}
	if req.Confirm {
		if req.Account == "" || req.Generation < 1 {
			return out, invalid("confirmation requires the recorded account ID and generation")
		}
	} else if req.Account != "" || req.Generation != 0 {
		return out, invalid("preview takes no account or generation")
	}
	// Same order as activation. Don't queue a confirmation behind a switch.
	if !a.switchMu.TryLock() {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "another account switch is running; wait for it to end"}
	}
	defer a.switchMu.Unlock()
	end, ok := a.service.AgyExclusive()
	if !ok {
		return out, &contract.Error{Code: contract.ErrConflict, Message: errAgyBusy.Error()}
	}
	defer end()
	st := a.service.store
	cutover, _, err := st.AgyCutover(ctx)
	if err != nil {
		return out, failure(err)
	}
	if !cutover.Verified && !cutover.Isolated {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "stop-held requires an isolated or verified Antigravity runtime"}
	}
	snapshot, err := st.ProviderActivations(ctx)
	if err != nil {
		return out, failure(err)
	}
	row := snapshot.Providers[contract.ProviderAgy]
	if row.State != contract.ProviderHeld {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "Antigravity is not held"}
	}
	live := row.Live
	if live.Account == "" && !req.Confirm {
		return out, nil
	}
	if live != row.Activation || live.Account == "" || live.Generation < 1 {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "no matching published Antigravity runtime is recorded; check the hold before retrying"}
	}
	out.Account, out.Generation = live.Account, live.Generation
	if !req.Confirm {
		return out, nil
	}
	if req.Account != live.Account || req.Generation != live.Generation {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "the recorded runtime changed; preview the hold again"}
	}
	if a.runtimes == nil {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "runtime supervisor unavailable"}
	}
	// Once authorized, finish the bounded local stop and its live-generation
	// CAS even if the owner disconnects. No Begin, launch or account lookup.
	if err := a.stopLive(context.WithoutCancel(ctx), live, a.runtimes.StopPublished); err != nil {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "could not confirm and record the runtime stop; Antigravity stays held. Check the receipt, runtime identity and recorded hold before retrying"}
	}
	out.Stopped = true
	return out, nil
}

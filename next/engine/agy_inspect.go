package engine

import (
	"context"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// AgyInspect is the owner's pre-cutover observation, not an activation
// preview. Never look up an account, start a connection or take a hold.
func (a *AccountActions) AgyInspect(ctx context.Context, caller contract.Principal, _ contract.AgyInspectRequest) (contract.AgyInspectResponse, *contract.Error) {
	var out contract.AgyInspectResponse
	if caller.Kind != contract.PrincipalOwner {
		return out, forbidden()
	}
	if !a.agyInspectMu.TryLock() {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "legacy inventory already running"}
	}
	defer a.agyInspectMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	st := a.service.store
	snapshot, err := st.HostRegistrations(ctx)
	if err != nil || a.agyVerifier == nil {
		return out, &contract.Error{Code: contract.ErrUnavailable, Message: "legacy inventory unavailable"}
	}
	open := snapshot.Open()
	if len(open) == 0 {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "no registered hosts to inspect"}
	}
	evidence, err := a.agyVerifier.Verify(ctx, "", snapshot, 10*time.Second)
	// Verify checks the original drivers and master pins across the batch.
	// Reject *every* count if that batch failed, a registration changed or a
	// cutover began. No evidence or host/driver diagnostics leave the engine.
	var failure string
	if err != nil {
		failure = "batch-unavailable"
	} else if current, err := st.AgyInspectionCurrent(ctx, snapshot); err != nil || !current {
		failure = "batch-changed"
	}
	if ctx.Err() != nil {
		failure = "deadline"
	}
	for i, reg := range open {
		h := contract.AgyInspectHost{Host: reg.Host, Registration: reg.ID, Failure: failure}
		if err == nil {
			e := evidence[i]
			h.ElapsedMS = e.Elapsed.Milliseconds()
			if failure == "" {
				if e.ExecOnly() {
					h.ExecOnly = true
				} else if e.Verified {
					h.Inert = new(len(e.Retained))
				} else {
					h.Failure = e.Stage
				}
			}
		}
		out.Hosts = append(out.Hosts, h)
	}
	return out, nil
}

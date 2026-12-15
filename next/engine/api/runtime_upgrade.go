package api

import (
	"context"
	"errors"
	"fmt"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/store"
)

// This is a protocol between two adjacent engine releases at the owner
// socket only. The staged binary owns the offline prepare operation.
const RuntimeMaintenance contract.Method = "runtime.maintenance"

type MaintenanceRequest struct {
	Mode   string
	Ticket store.RuntimeTicket
}

func (a *API) SetRuntimeMaintenance(st *store.Store, artifact string, probe func(context.Context, private.Activation) error) {
	a.maintenance = func(ctx context.Context, req MaintenanceRequest) (store.RuntimeTicket, *contract.Error) {
		var result store.RuntimeTicket
		var err error
		switch req.Mode {
		case "fence":
			if req.Ticket.Store == "" || req.Ticket.Artifact == "" {
				return result, invalid()
			}
			result, err = st.FenceRuntimePreview(ctx, req.Ticket)
		case "release":
			err = st.ReleaseRuntimeFence(ctx, req.Ticket.ID)
		case "verify":
			if req.Ticket.Artifact != artifact {
				return result, invalid()
			}
			var snapshot store.ProviderActivations
			if snapshot, err = st.VerifyRuntimeUpgrade(ctx, req.Ticket); err == nil {
				for _, row := range snapshot.Providers {
					if err = probe(ctx, row.Activation); err != nil {
						err = fmt.Errorf("%s generation %d not ready: %w", row.Provider, row.Generation, err)
						break
					}
				}
				if err == nil {
					_, err = st.VerifyRuntimeUpgrade(ctx, req.Ticket)
				}
			}
		default:
			err = errors.New("invalid runtime maintenance operation")
		}
		if err != nil {
			return result, &contract.Error{Code: contract.ErrConflict, Message: err.Error()}
		}
		return result, nil
	}
}

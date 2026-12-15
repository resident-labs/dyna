package api

import (
	"context"
	"errors"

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
			err = st.VerifyRuntimeUpgrade(ctx, req.Ticket, probe)
		default:
			err = errors.New("invalid runtime maintenance operation")
		}
		if err != nil {
			return result, &contract.Error{Code: contract.ErrConflict, Message: err.Error()}
		}
		return result, nil
	}
}

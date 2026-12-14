package agent

import (
	"context"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/agy"
)

const (
	agyDynaPath    = "/dyna-agy/"
	agySandboxPath = "/sandbox-agy/"
)

// A clean setup refusal leaves the worker up to report a setup failure. The channel calls setupTurn
// serially, before a conversation can be bound or deliveries acknowledged. A replay of the same
// turn gets the same refusal; only a new turn can try connecting again.
type agySession struct {
	*agy.Harness
	acpSetup
}

type acpSetup struct {
	connect     func(context.Context) error
	refusal     error
	refusedTurn contract.TurnID
}

func (s *acpSetup) setupTurn(turn contract.TurnID) (func(context.Context) error, error) {
	if s.refusal == nil {
		return nil, nil
	}
	if s.refusedTurn == "" || s.refusedTurn == turn {
		s.refusedTurn = turn
		return nil, s.refusal
	}
	return func(ctx context.Context) error {
		limited, cancel := context.WithTimeout(ctx, box.SessionStartupBudget)
		defer cancel()
		s.refusal = s.connect(limited)
		s.refusedTurn = turn
		return s.refusal
	}, nil
}

// A refusal keeps a provider conversation available
// to report the failure without consuming input. Only a new turn can retry.
func startAgySession(ctx context.Context, cfg agy.Config, activity *activity) (*agySession, error) {
	h, err := agy.Prepare(cfg)
	if err != nil {
		return nil, err
	}
	err = h.Connect(ctx)
	switch err {
	case agy.ErrSignInRequired, agy.ErrSubscriptionRequired:
		// A box can start with no turn waiting. This notice does not wake it.
		cfg.Notice(err.Error())
	case nil, agy.ErrResumeLaunch, agy.ErrResumeFailed:
	default:
		return nil, err
	}
	h.Activity = activity.set
	h.Finished = activity.finish
	return &agySession{Harness: h, acpSetup: acpSetup{connect: h.Connect, refusal: err}}, nil
}

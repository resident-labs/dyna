package engine

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

func (s *Service) TaskResume(ctx context.Context, caller contract.Principal, req contract.TaskResumeRequest) (contract.TaskResumeResponse, *contract.Error) {
	var out contract.TaskResumeResponse
	room, e := s.taskRoom(ctx, caller, req.Room)
	if e != nil {
		return out, e
	}
	req.Room = room
	if req.Lead == "" || req.Cycle < 1 {
		return out, invalid("supply the lead and exact suspended cycle from task list")
	}
	task, err := s.store.ResumeStanding(ctx, caller, req)
	if errors.Is(err, store.ErrStandingChanged) {
		return out, &contract.Error{Code: contract.ErrConflict, Message: "resume needs the exact suspended cycle, with its turn and jobs finished, in an unpaused room"}
	}
	if err != nil {
		return out, failure(err)
	}
	s.pokeTasks()
	out.Task = task
	return out, nil
}

func (s *Service) pokeTasks() {
	select {
	case s.taskPoke <- struct{}{}:
	default:
	}
	select {
	case s.settlementPoke <- struct{}{}:
	default:
	}
}

// The provider can close an HTTP/2 link while already admitted requests are
// still unwinding. Count them before their first binding check. Once the old
// conversation is deleted, a later handler cannot pass that check.
func (s *Service) standingHandler(lead contract.SessionID, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.taskHandlerMu.Lock()
		s.taskHandlers[lead]++
		s.taskHandlerMu.Unlock()
		defer func() {
			s.taskHandlerMu.Lock()
			s.taskHandlers[lead]--
			if s.taskHandlers[lead] == 0 {
				delete(s.taskHandlers, lead)
			}
			s.taskHandlerMu.Unlock()
		}()
		next.ServeHTTP(w, r)
	})
}

// A slow host must never block the deadline clock. There is no polling:
// TurnEnded, BoxChanged, a resume or engine startup revisits the queue.
func (s *Service) runSettlements(ctx context.Context) {
	for ctx.Err() == nil {
		pending, err := s.store.Settlements(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("read standing settlements", "err", err)
		}
		for _, key := range pending {
			if ctx.Err() != nil {
				return
			}
			attempt, cancel := context.WithTimeout(ctx, time.Minute)
			err := s.settleStanding(attempt, key)
			cancel()
			if err != nil && ctx.Err() == nil && !errors.Is(err, store.ErrStandingChanged) {
				slog.Warn("standing settlement unconfirmed", "lead", key.Lead, "cycle", key.Cycle, "err", err)
				if err := s.store.SuspendStanding(ctx, key, "Could not confirm all prior work and the workspace stopped."); err != nil {
					slog.Error("suspend standing task", "err", err)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-s.settlementPoke:
		}
	}
}

func (s *Service) settleStanding(ctx context.Context, key store.Settlement) error {
	stopped, err := s.store.PrepareSettlement(ctx, key)
	if err != nil {
		return err
	}
	if !stopped {
		s.reconciler.Kick()
		return nil
	}
	if err := s.retireWorkers(ctx, key.Lead, ""); err != nil {
		return err
	}
	s.taskHandlerMu.Lock()
	busy := s.taskHandlers[key.Lead] != 0
	s.taskHandlerMu.Unlock()
	if busy {
		return errors.New("prior provider requests still in flight")
	}
	release, recheck, err := s.fenceStandingBox(ctx, key.Lead, key.Cycle)
	if err != nil {
		return err
	}
	defer release()
	if err := s.store.RearmStanding(ctx, key, recheck); err != nil {
		return err
	}
	select {
	case s.taskPoke <- struct{}{}:
	default:
	}
	return nil
}

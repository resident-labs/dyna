package agent

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
)

func (a *Agents) RemoteReady(id contract.AgentID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if run := a.running[id]; run != nil {
		select {
		case <-run.ready:
		default:
			close(run.ready)
		}
	}
}

// The dispatch holds the box's slots until the provider returns its answer.
// A stop still asks for partial text before cancelling the waiting HTTP call.
func (a *Agents) dispatch(ctx context.Context, run *agentRunning, turn contract.AgentTurn) (contract.AgentDispatchResponse, error) {
	request, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	go func() {
		select {
		case <-run.ready:
		case <-ctx.Done():
			cancel()
			return
		case <-request.Done():
			return
		}
		for {
			control := contract.AgentControlRequest{ID: turn.ID}
			select {
			case <-request.Done():
				return
			case <-ctx.Done():
				control.Stop = true

			case <-run.steer:
				run.mu.Lock()
				control.Text = strings.Join(run.pending, "\n\n")
				run.pending = nil
				run.mu.Unlock()
				if control.Text == "" {
					continue
				}
			}
			delivery, done := context.WithTimeout(request, agentSettle)
			err := a.config.Engine.AgentControl(delivery, control)
			done()
			if err != nil && request.Err() == nil {
				log.Printf("agent %s: control: %v", turn.ID, err)
			}
			if control.Stop {
				select {
				case <-request.Done():
				case <-time.After(2 * agentSettle):
					cancel()
				}
				return
			}
		}
	}()
	return a.config.Engine.AgentDispatch(request, contract.AgentDispatchRequest{Workspace: a.config.Workspace, Turn: turn})
}

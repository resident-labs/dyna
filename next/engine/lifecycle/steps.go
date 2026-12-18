package lifecycle

import (
	"context"
	"errors"
	"log"
	"strconv"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

func (r *Reconciler) retryAt(failures int) time.Time {
	delay := 30 * time.Second
	for i := 1; i < failures && delay < 10*time.Minute; i++ {
		delay *= 2
	}
	if delay > 10*time.Minute {
		delay = 10 * time.Minute
	}
	return r.now().Add(delay)
}

func (r *Reconciler) step(ctx context.Context, row store.LifecycleBox) error {
	rows, err := r.store.LifecycleBoxes(ctx)
	if err != nil {
		return err
	}
	current := false
	for _, saved := range rows {
		if saved.ID == row.ID && saved.State == row.State && saved.Want == row.Want && saved.DueAt.Equal(row.DueAt) {
			current = true
			break
		}
	}
	if !current {
		return nil
	}
	if row.Want == store.WantClose || row.Want == store.WantDiscard {
		return r.closeStep(ctx, row)
	}
	b := row.Box
	next := b
	var due time.Time
	failures := row.Failures
	var cause contract.FailureCause
	var runtimeFailure bool
	// permanent is a creation no retry can mend.
	var permanent bool
	var createPhase contract.CreatePhase
	var workErr error
	switch {
	case b.State == contract.BoxLost:
		status, found, inspectErr := r.boxes.Inspect(ctx, b.ID)
		workErr = inspectErr
		if workErr != nil || found && status.Running && !r.view.Connected(b.Session) {
			due = r.now().Add(60 * time.Second)
		} else if found && status.Running {
			next.State, next.Reason = contract.BoxReady, ""
		} else if found {
			next.State, next.Reason = contract.BoxStopped, containerStoppedReason
			if row.Want == store.WantRun && b.Reason == boxDisconnectedReason {
				failures++
				if failures >= 3 {
					next.State, cause = contract.BoxFailed, contract.CauseStartFailed
				} else if failures > 1 {
					// The first crash restarts at once; the 60 s disconnect wait already passed.
					due = r.retryAt(failures)
				}
			}
		} else {
			next.State, next.Reason = contract.BoxFailed, "container missing"
			cause = contract.CauseHostLost
		}
	case row.Want == store.WantStop:
		// A terminal admitted after this check ends with the box. WakeTerminal already set
		// want=run, so the box restarts; serializing admission would bring back the per-session lock.
		if r.view.OpenTerminal(b.Session) {
			return r.store.WakeTerminal(ctx, b.ID)
		}
		stopCtx, cancelStop := context.WithTimeout(ctx, box.StartStepBudget)
		defer cancelStop()
		removeVolumes, err := r.store.CanRemoveBoxVolumes(stopCtx, b.ID, b.Host)
		if err != nil {
			return err
		}
		if removeVolumes || b.Image == "" {
			if b.Host != "" {
				workErr = r.boxes.Remove(stopCtx, b.ID)
			}
			if workErr == nil {
				next.Image = ""
			}
		} else {
			workErr = r.boxes.Stop(stopCtx, b.ID)
		}
		var superseded box.NamespaceSuperseded
		if errors.As(workErr, &superseded) {
			workErr = nil
		}
		if workErr == nil {
			next.State = contract.BoxStopped
		} else {
			failures++
			due = r.retryAt(failures)
		}
	case b.State == contract.BoxCreating:
		r.mu.Lock()
		fresh := r.fresh[b.ID]
		delete(r.fresh, b.ID)
		repos := r.repos
		r.mu.Unlock()
		createCtx, cancelCreate := r.createContext(ctx)
		defer cancelCreate()
		phase := contract.CreatePhaseRemoveOld
		steps := box.NewStepLog("box " + string(b.ID))
		if !fresh {
			workErr = r.boxes.Remove(createCtx, b.ID)
			steps.Done("remove old")
		}
		var sources []contract.BoxRepo
		if workErr == nil && repos != nil {
			phase = contract.CreatePhaseRepository
			progress, ok := r.boxes.(StartReporter)
			if ok {
				progress.SetStartStep(b.ID, b.Host, contract.StartRepository)
			}
			sources, workErr = repos.Get(createCtx, b.Session, b.Host, true)
			if ok {
				progress.SetStartStep(b.ID, b.Host, "")
			}
			steps.Done("repositories")
		}
		if workErr == nil {
			cancelCreate()
			phase = contract.CreatePhaseBox
			next.Image, workErr = r.boxes.Create(ctx, BoxSpec{Box: b.ID, Session: b.Session, Room: b.Room, Host: b.Host, Slice: b.Slice, Size: b.Size, Repos: sources, GPUCard: b.GPUDevice()})
			steps.Done("create")
		}
		// A deadline or cancellation says nothing about the host, whatever step it cut short.
		createCause := context.Cause(createCtx)
		if phase == contract.CreatePhaseBox {
			createCause = context.Cause(ctx)
		}
		cut := errors.Is(createCause, context.DeadlineExceeded) || errors.Is(createCause, context.Canceled)
		var runtimeErr box.RuntimeCreateError
		var stepTimeout box.StepTimeout
		var shareErr box.ShareDown
		// A mount that is only down for now counts as any host failure; one that cannot ever come up is quarantined at once below.
		runtimeFailure = !cut && (errors.As(workErr, &stepTimeout) || errors.As(workErr, &runtimeErr) || errors.As(workErr, &shareErr) && !shareErr.Permanent)
		if workErr != nil {
			createPhase = phase
			log.Printf("box %s: creation failed in %s: %v", b.ID, phase, workErr)
		}
		var mount box.MissingMount
		var missing box.MissingDevice
		if errors.As(workErr, &missing) {
			next.State, next.Reason = contract.BoxFailed, missing.Error()
			if missing.Need == box.NeedKVM {
				cause = contract.CauseKVMDeviceMissing
			} else {
				cause = contract.CauseNestedDeviceMissing
			}
		} else if errors.As(workErr, &mount) {
			next.State, next.Reason, cause = contract.BoxFailed, mount.Error(), contract.CauseCreateFailed
			permanent = true
		} else if workErr != nil {
			failures++
			if errors.Is(createCause, context.DeadlineExceeded) {
				failures = 3
			}
			if failures >= 3 {
				next.State, next.Reason = contract.BoxFailed, string(contract.CauseCreateFailed)
				cause = contract.CauseCreateFailed
				if errors.As(workErr, &stepTimeout) {
					next.Reason = stepTimeout.Error()
				}
				var stack box.StackError
				if errors.As(workErr, &stack) {
					next.Reason = stack.Error()
				}
			} else {
				next.State, next.Reason = contract.BoxPending, string(box.PendingCreateRetry)
				due = r.retryAt(failures)
			}
		} else {
			next.State = contract.BoxStarting
			due = r.now().Add(60 * time.Second)
		}
	case !row.DueAt.IsZero():
		reason := "no hello within 60 s"
		if b.Reason == box.SessionStartupReason {
			reason = "session initialization exceeded 10 min"
		}
		hadTurns, err := r.store.SessionHasTurns(ctx, b.Session)
		if err != nil {
			return err
		}
		if hadTurns {
			workErr = r.boxes.Stop(ctx, b.ID)
			if workErr == nil {
				next.State, next.Reason = contract.BoxStopped, reason
				failures++
				due = r.retryAt(failures)
				cause = contract.CauseNoHello
				if failures >= 3 {
					cause = contract.CauseStartFailed
				}
			}
		} else {
			workErr = r.boxes.Remove(ctx, b.ID)
			if workErr == nil {
				next.State = contract.BoxFailed
				next.Reason = reason
				cause = contract.CauseNoHello
			}
		}
		if workErr != nil {
			failures++
			due = r.retryAt(failures)
		}
	default:
		status, found, inspectErr := r.boxes.Inspect(ctx, b.ID)
		image, imageErr := r.boxes.CurrentImage(ctx, b.Session, b.Host, b.Image)
		if imageErr != nil {
			next.Reason = imageErr.Error()
		}
		if inspectErr != nil {
			workErr = inspectErr
		} else if imageErr != nil {
			workErr = imageErr
		} else if stale := image.Tag != b.Image || status.Stack != image.StackHash(); stale || !found || status.StaleLayout {
			r.mu.Lock()
			repos := r.repos
			r.mu.Unlock()
			var sources []contract.BoxRepo
			if repos != nil {
				sources, workErr = repos.Get(ctx, b.Session, b.Host, false)
			}
			if workErr == nil {
				workErr = r.boxes.Recreate(ctx, BoxSpec{Box: b.ID, Session: b.Session, Room: b.Room, Host: b.Host, Slice: b.Slice, Size: b.Size, Repos: sources, Needs: image.Needs, Stack: image.Stack, GPUCard: b.GPUDevice()}, image.Tag)
			}
			if workErr == nil {
				var notice *contract.Event
				if stale {
					var event contract.Event
					event, workErr = r.event(b.Room, contract.Principal{Kind: contract.PrincipalEngine}, contract.SessionRestarted{Session: b.Session, ImageUpdated: true, ClientID: "box-restart:" + string(b.ID) + ":image:" + image.Tag})
					notice = &event
				}
				if workErr == nil {
					workErr = r.store.SetRecreated(ctx, b.ID, image.Tag, notice)
					next.Image = image.Tag
				}
			}
		} else {
			workErr = r.boxes.Start(ctx, b.ID)
			// A container that stopped by itself (a host reboot, a crash) comes back with nothing to run, so the session is told.
			if workErr == nil && b.Reason == containerStoppedReason {
				var event contract.Event
				if event, workErr = r.event(b.Room, contract.Principal{Kind: contract.PrincipalEngine}, contract.SessionRestarted{Session: b.Session, Stopped: true, ClientID: "box-restart:" + string(b.ID) + ":stopped:" + strconv.FormatInt(b.Updated.UnixMilli(), 10)}); workErr == nil {
					workErr = r.store.NoticeRestarted(ctx, event)
				}
			}
		}
		var mount box.MissingMount
		var missing box.MissingDevice
		if errors.As(workErr, &missing) {
			next.State, next.Reason = contract.BoxFailed, missing.Error()
			if missing.Need == box.NeedKVM {
				cause = contract.CauseKVMDeviceMissing
			} else {
				cause = contract.CauseNestedDeviceMissing
			}
		} else if errors.As(workErr, &mount) {
			next.State, next.Reason, cause = contract.BoxFailed, mount.Error(), contract.CauseStartFailed
		} else if workErr != nil {
			next.State = contract.BoxStopped
			failures++
			due = r.retryAt(failures)
			if failures == 2 {
				next.Reason = workErr.Error()
				cause = contract.CauseStartFailed
			}
		} else {
			// The start that told the session, or the recreate that did, uses up the reason it was found stopped for.
			if next.Reason == containerStoppedReason {
				next.Reason = ""
			}
			due = r.now().Add(60 * time.Second)
		}
	}
	if ctx.Err() != nil {
		if row.Want != store.WantStop || workErr != nil {
			return ctx.Err()
		}
		// A successful stop is an observed fact even if close cancelled it.
		ctx = context.WithoutCancel(ctx)
	}
	if row.Want == store.WantStop && b.State != contract.BoxLost && workErr != nil {
		return errors.Join(r.store.RetryStartStop(ctx, row, due, failures), workErr)
	}
	changed, err := r.change(ctx, b, next, due, failures, cause, createPhase, runtimeFailure, permanent)
	var shareDown box.ShareDown
	if changed && err == nil && errors.As(workErr, &shareDown) && shareDown.Permanent {
		err = r.store.QuarantineShare(ctx, b)
	}
	if changed && err == nil && next.State == contract.BoxStopped {
		r.view.BoxStopped(ctx, b.Session)
	}
	return errors.Join(err, workErr)
}

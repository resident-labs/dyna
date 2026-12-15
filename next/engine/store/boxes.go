package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// BoxWant is the durable desired lifecycle state of a box.
type BoxWant string

const (
	WantRun     BoxWant = "run"
	WantStop    BoxWant = "stop"
	WantClose   BoxWant = "close"
	WantDiscard BoxWant = "discard"
)

// LifecycleBox combines observed and desired state for reconciliation.
type LifecycleBox struct {
	box.Box
	Profile    contract.ProfileName
	LaunchHeld bool
	Want       BoxWant
	DueAt      time.Time
	Failures   int
	RetryHost  contract.HostName // nonempty consumes the one-other-host budget and excludes this first failed host
	Paused     bool
	Deleting   bool
	Limits     contract.RoomLimits
	Only       []string // its room's rule
}

func (s *Store) Boxes(ctx context.Context) ([]box.Box, error) {
	rows, err := s.lifecycleBoxes(ctx, false)
	if err != nil {
		return nil, err
	}
	var boxes []box.Box
	for _, row := range rows {
		boxes = append(boxes, row.Box)
	}
	return boxes, nil
}

func (s *Store) LifecycleBoxes(ctx context.Context) ([]LifecycleBox, error) {
	return s.lifecycleBoxes(ctx, true)
}

func (s *Store) lifecycleBoxes(ctx context.Context, activeOnly bool) ([]LifecycleBox, error) {
	rows, err := s.Read().QueryContext(ctx, `SELECT b.id,b.session,b.host,b.image,b.size,b.state,b.reason,b.slice,b.created_at,b.updated_at,b.want,b.due_at,b.failures,b.create_retry_host,b.gpu_gib,b.gpu_index,b.agy,
 s.room,r.cpus,r.mem_bytes,r.paused_at IS NOT NULL,r.state='deleting',r.only_hosts,s.profile,`+heldAgyBox+`
 FROM boxes b JOIN sessions s ON s.id=b.session JOIN rooms r ON r.id=s.room
 WHERE NOT ? OR (NOT (b.state='deleted' AND s.closed_at IS NOT NULL) AND NOT EXISTS(SELECT 1 FROM retained_boxes rb WHERE rb.host=b.host AND rb.box=b.id))
 ORDER BY s.created_at,b.id`, activeOnly)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var boxes []LifecycleBox
	for rows.Next() {
		var b LifecycleBox
		var host sql.NullString
		var size contract.BoxSizeName
		var created, updated, due int64
		var only string
		if err := rows.Scan(&b.ID, &b.Session, &host, &b.Image, &size, &b.State, &b.Reason, &b.Slice, &created, &updated, &b.Want, &due, &b.Failures, &b.RetryHost, &b.GPU, &b.GPUCard, &b.Agy, &b.Room, &b.Limits.CPUs, &b.Limits.MemBytes, &b.Paused, &b.Deleting, &only, &b.Profile, &b.LaunchHeld); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(only), &b.Only); err != nil {
			return nil, err
		}
		b.Host = contract.HostName(host.String)
		var ok bool
		b.Size, ok = box.Size(size)
		if !ok {
			return nil, box.TransitionError{From: b.State, To: b.State}
		}
		if due != 0 {
			b.DueAt = time.UnixMilli(due)
		}
		b.PlacedAt = time.UnixMilli(created)
		b.Updated = time.UnixMilli(updated)
		boxes = append(boxes, b)
	}
	return boxes, rows.Err()
}

// SessionPinnedHost returns the host a session's box was pinned to, or empty if unpinned.
func (s *Store) SessionPinnedHost(ctx context.Context, room contract.RoomID, session contract.SessionID) (contract.HostName, error) {
	var host contract.HostName
	var restarted bool
	err := s.Read().QueryRowContext(ctx, `SELECT coalesce(json_extract(CAST(body AS TEXT),'$.host'),''),coalesce(json_extract(CAST(body AS TEXT),'$.from'),'')='failed' FROM events WHERE room=? AND type='box.changed' AND json_extract(CAST(body AS TEXT),'$.session')=? AND json_extract(CAST(body AS TEXT),'$.to')='pending' AND (coalesce(json_extract(CAST(body AS TEXT),'$.from'),'')='' OR (from_kind='owner' AND json_extract(CAST(body AS TEXT),'$.from')='failed') OR (from_kind IN ('owner','session') AND json_extract(CAST(body AS TEXT),'$.from')='pending')) ORDER BY seq DESC LIMIT 1`, room, session).Scan(&host, &restarted)
	if errors.Is(err, sql.ErrNoRows) || restarted {
		return "", nil
	}
	return host, err
}

func (s *Store) Box(ctx context.Context, id contract.BoxID) (box.Box, error) {
	boxes, err := s.Boxes(ctx)
	if err != nil {
		return box.Box{}, err
	}
	for _, b := range boxes {
		if b.ID == id {
			return b, nil
		}
	}
	return box.Box{}, sql.ErrNoRows
}

// ErrSizeChanged says the box's size changed after the caller read it, so what it decided is stale.
var ErrSizeChanged = errors.New("box size changed meanwhile")

// SetBoxSize changes the size of a session's box from the size the caller decided on, records the change and tells the
// session, in one transaction. Admission reads the size on its next pass; the box's slice takes it at the next start.
func (s *Store) SetBoxSize(ctx context.Context, target contract.SessionID, from, size contract.BoxSizeName, event contract.Event) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		tree, err := loadTree(ctx, tx, event.Room)
		if err != nil {
			return err
		}
		if !tree.CanManage(event.From, target) {
			return ErrTreeForbidden
		}
		result, err := tx.ExecContext(ctx, "UPDATE boxes SET size=? WHERE session=? AND size=?", size, target, from)
		if err := noRows(result, err, ErrSizeChanged); err != nil {
			return err
		}
		seq, err := s.AppendEvent(tx, event)
		if err != nil {
			return err
		}
		return s.InsertDelivery(ctx, tx, seq, event.Body, contract.Delivery{To: contract.Principal{Kind: contract.PrincipalSession, Session: target}, Surface: contract.SurfaceSession, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}})
	})
}

// TransitionBox changes the record and publishes its event in one transaction. Only SetBoxSize writes a box's size, so a
// transition decided on an older read cannot put an old size back.
func (s *Store) TransitionBox(ctx context.Context, b box.Box, to contract.BoxState, reason string, event contract.Event) (box.Box, error) {
	next, body, err := box.Transition(b, to, reason, event.Time)
	if err != nil {
		return box.Box{}, err
	}
	body.Cause = event.Body.(contract.BoxChanged).Cause
	event.Body = body
	err = s.Write(ctx, func(tx *sql.Tx) error {
		admission := (b.State == contract.BoxPending || b.State == contract.BoxStopped) && (next.State == contract.BoxCreating || next.State == contract.BoxStarting)
		if admission {
			if ok, err := permitsPlacement(ctx, tx, next.Host); err != nil {
				return err
			} else if !ok {
				return sql.ErrNoRows
			}
		}
		if s.volumeRemovals[b.ID] != nil && (admission || next.State == contract.BoxReady) {
			return sql.ErrNoRows
		}
		var host *contract.HostName
		if next.Host != "" {
			host = &next.Host
		}
		result, err := tx.ExecContext(ctx, "UPDATE boxes SET host=?,image=?,state=?,reason=?,slice=?,updated_at=?,due_at=CASE WHEN ?='ready' THEN 0 ELSE due_at END WHERE id=? AND state=? AND (want='run' OR ?!='ready') AND (?!='ready' OR ? NOT IN ('creating','starting') OR due_at=0 OR due_at>?) AND (?!='lost' OR ?!='ready' OR EXISTS (SELECT 1 FROM hosts WHERE name=boxes.host AND state!='unreachable' AND state!='removed'))", host, next.Image, next.State, next.Reason, next.Slice, event.Time.UnixMilli(), next.State, next.ID, b.State, next.State, next.State, b.State, event.Time.UnixMilli(), b.State, next.State)
		if err := noRows(result, err, sql.ErrNoRows); err != nil {
			return err
		}
		_, err = s.AppendEvent(tx, event)
		return err
	})
	return next, err
}

// FailWorkspaceStartup publishes the probe failure only if the same workspace
// is still starting. Reconnects, closing boxes and superseded processes cannot
// take down a healthy workspace or overwrite its recovery.
func (s *Store) FailWorkspaceStartup(ctx context.Context, id contract.BoxID, workspace string, event contract.Event) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE boxes SET state='failed',reason=?,updated_at=?,due_at=0
 WHERE id=? AND state='starting' AND want='run' AND EXISTS
 (SELECT 1 FROM box_workspaces WHERE box=boxes.id AND generation=?)`, event.Body.(contract.BoxChanged).Reason, event.Time.UnixMilli(), id, workspace)
		if err := noRows(result, err, sql.ErrNoRows); err != nil {
			return err
		}
		_, err = s.AppendEvent(tx, event)
		return err
	})
}

// WakeLostInventory schedules inventory; an in-flight check may defer it by up to 60 seconds.
func (s *Store) WakeLostInventory(ctx context.Context, id contract.BoxID) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE boxes SET due_at=0 WHERE id=? AND state='lost' AND due_at!=0`, id)
		return err
	})
}

// SetBoxLifecycle commits an observed transition and retry data together.
// A stale observed state returns false without publishing an event.
func (s *Store) SetBoxLifecycle(ctx context.Context, old, next box.Box, due time.Time, failures int, event contract.Event) (bool, error) {
	changed := old.State != next.State || old.Reason != next.Reason
	if old.State != next.State {
		_, body, err := box.Transition(old, next.State, next.Reason, event.Time)
		if err != nil {
			return false, err
		}
		body.Host = next.Host
		body.Cause = event.Body.(contract.BoxChanged).Cause
		event.Body = body
	} else if changed {
		if old.State != contract.BoxPending && old.State != contract.BoxStarting {
			return false, box.TransitionError{From: old.State, To: next.State}
		}
		cause := event.Body.(contract.BoxChanged).Cause
		event.Body = contract.BoxChanged{Box: old.ID, Session: old.Session, Host: next.Host, From: old.State, To: next.State, Reason: next.Reason, Cause: cause}
	}
	var dueMS int64
	if !due.IsZero() {
		dueMS = due.UnixMilli()
	}
	var updated bool
	err := s.Write(ctx, func(tx *sql.Tx) error {
		var host *contract.HostName
		if next.Host != "" {
			host = &next.Host
		}
		admission := (old.State == contract.BoxPending || old.State == contract.BoxStopped) && next.State != contract.BoxClosing && next.State != contract.BoxStopped
		if admission && (next.State == contract.BoxCreating || next.State == contract.BoxStarting) {
			if err := checkTaskAdmission(ctx, tx, old.Session); errors.Is(err, ErrTaskEnded) {
				return nil
			} else if err != nil {
				return err
			}
			if ok, err := permitsPlacement(ctx, tx, next.Host); err != nil || !ok {
				return err
			}
		}
		if s.volumeRemovals[old.ID] != nil && (admission || next.State == contract.BoxReady) {
			return nil
		}
		// created_at is the allocation time for disk accounting, not the waiter's enqueue time.
		// A stored Stop is not host loss, even when an old run snapshot races it.
		// A lost box is inspected every minute. Retrying must not restart the clock for its failure notice.
		result, err := tx.ExecContext(ctx, `UPDATE boxes SET host=?,image=?,state=?,reason=?,slice=?,gpu_index=?,created_at=CASE WHEN state='pending' AND ?='creating' AND image='' THEN ? ELSE created_at END,updated_at=CASE WHEN state='lost' AND ?='lost' THEN updated_at ELSE ? END,due_at=?,failures=?,create_generation=CASE WHEN ?='creating' THEN coalesce((SELECT create_generation FROM hosts WHERE name=?),0) ELSE create_generation END WHERE id=? AND state=? AND (? NOT IN ('starting','ready') OR want='run') AND (NOT ? OR (want='run' AND due_at<=?)) AND (?!='creating' OR image!='' OR EXISTS (SELECT 1 FROM hosts WHERE name=? AND create_problem='')) AND (?!='lost' OR ?='closing' OR EXISTS (SELECT 1 FROM hosts WHERE name=boxes.host AND state='ready')) AND (?!='lost' OR ?!='ready' OR want IN ('run','stop')) AND (?!='ready' OR ?!='lost' OR want!='stop')`, host, next.Image, next.State, next.Reason, next.Slice, next.GPUCard, next.State, event.Time.UnixMilli(), next.State, event.Time.UnixMilli(), dueMS, failures, next.State, host, old.ID, old.State, next.State, admission, event.Time.UnixMilli(), next.State, host, old.State, next.State, old.State, next.State, old.State, next.State)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		updated = true
		if changed {
			seq, err := s.AppendEvent(tx, event)
			if err != nil {
				return err
			}
			if event.Body.(contract.BoxChanged).Cause == contract.CauseStartFailed && failures == 2 {
				// Keep retrying. The session reads the actual start error on its next turn,
				// from the same durable event the owner sees, without a second feed notice.
				return s.InsertDelivery(ctx, tx, seq, event.Body, contract.Delivery{To: contract.Principal{Kind: contract.PrincipalSession, Session: old.Session}, Surface: contract.SurfaceEngine, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}})
			}
		}
		return nil
	})
	return updated, err
}

// QuarantineShare keeps session boxes off the host that a create just found without its shared folder, as the host check does
// for a host that cannot mount it. It is for a box that built nothing there: a box with files on the host is not moved. Boxes
// waiting there that built nothing place elsewhere, and the failed box detaches on restart.
func (s *Store) QuarantineShare(ctx context.Context, b box.Box) error {
	if b.Image != "" {
		return nil
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE hosts SET create_problem=?1 WHERE name=?2 AND create_problem='' AND create_generation=(SELECT create_generation FROM boxes WHERE id=?3)`, contract.HostProblemShareUnavailable, b.Host, b.ID)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			return err
		}
		return detachWaitingCreates(ctx, tx, b.Host)
	})
}

// FinishCreate records the host result without overwriting a concurrent hello. A permanent failure is one no retry can mend, as a
// source the box mounts that is missing: the box fails with the failure text, with no further attempt and no other host.
// It does not count against the host.
func (s *Store) FinishCreate(ctx context.Context, b box.Box, image, failure string, due time.Time, failures int, event contract.Event, runtimeFailure bool, permanent bool) error {
	finished, ok := event.Body.(contract.BoxChanged)
	if !ok {
		return fmt.Errorf("finish create of box %s: event body is %T, not a box change", b.ID, event.Body)
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		var state contract.BoxState
		var savedHost, retryHost contract.HostName
		var savedImage string
		if err := tx.QueryRowContext(ctx, `SELECT state,coalesce(host,''),image,create_retry_host FROM boxes WHERE id=?`, b.ID).Scan(&state, &savedHost, &savedImage, &retryHost); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return err
		}
		if savedHost != b.Host || state != contract.BoxCreating && state != contract.BoxStarting && state != contract.BoxReady {
			return nil
		}
		b.State = state
		cause := finished.Cause
		to := state
		reason := ""
		if failure != "" {
			image = b.Image
			if state != contract.BoxCreating || failures >= 3 || permanent {
				to, reason = contract.BoxFailed, string(contract.CauseCreateFailed)
				if failures >= 3 || permanent {
					reason = failure // the step may know more, as for a compose file that cannot run
				}
			} else {
				to, reason = contract.BoxPending, string(box.PendingCreateRetry)
			}
		} else if state == contract.BoxCreating {
			to = contract.BoxStarting
		}
		if to == contract.BoxFailed && cause == "" {
			cause = contract.CauseCreateFailed
		}
		if failure != "" && savedImage != "" {
			image = savedImage
		}
		terminalCreateFailure := to == contract.BoxFailed && cause == contract.CauseCreateFailed && !permanent
		safeState := savedHost != "" && state == contract.BoxCreating && savedImage == ""
		eligibility := createRetryUnknown
		if terminalCreateFailure && retryHost == "" && safeState {
			var err error
			eligibility, err = allocationRetryEligibility(ctx, tx, b.ID, event.Room)
			if err != nil {
				return err
			}
		}
		retry := terminalCreateFailure && retryHost == "" && safeState && eligibility == createRetryUnbound
		if retry {
			to, reason, image = contract.BoxPending, string(box.PendingOtherHostRetry), ""
			failures = 0
			due = time.Time{}
		}
		if terminalCreateFailure && !retry && retryHost == "" {
			switch {
			case !safeState || eligibility == createRetryUsed:
				reason = failure + "; automatic other-host retry unsafe: allocation already started or has session work"
			case eligibility == createRetryPinned:
				reason = failure + "; automatic other-host retry skipped: initial pinned placement"
			default:
				reason = failure + "; automatic other-host retry skipped: first-create provenance unknown"
			}
		}
		if to != state {
			_, body, err := box.Transition(b, to, reason, event.Time)
			if err != nil {
				return err
			}
			body.Cause, body.Phase = cause, finished.Phase
			if retry {
				body.Cause, body.Host = "", ""
			}
			if to == contract.BoxFailed && body.Cause == "" {
				body.Cause = contract.CauseCreateFailed
			}
			event.Body = body
		}
		dueMS := int64(0)
		if (to == contract.BoxStarting || to == contract.BoxPending) && !due.IsZero() {
			dueMS = due.UnixMilli()
		}
		// An agent that said hello before this write is already starting, with its own reason and its longer budget to open the
		// session: a successful create keeps both.
		greeted := failure == "" && state == contract.BoxStarting
		// A completed turn after an early hello may have reset the current failure count.
		result, err := tx.ExecContext(ctx, `UPDATE boxes SET host=CASE WHEN ? THEN NULL ELSE host END,create_retry_host=CASE WHEN ? THEN ? ELSE create_retry_host END,failed_create=CASE WHEN ?='failed' AND ?!='' THEN 1 ELSE 0 END,image=?,state=?,reason=CASE WHEN ? THEN reason ELSE ? END,due_at=CASE WHEN ? THEN due_at ELSE ? END,created_at=CASE WHEN ?='' THEN ? ELSE created_at END,failures=CASE WHEN ?='ready' THEN failures ELSE ? END WHERE id=? AND state=? AND want='run'`, retry, retry, b.Host, to, failure, image, to, greeted, reason, greeted, dueMS, failure, event.Time.UnixMilli(), state, failures, b.ID, state)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		if retry {
			_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO room_leftovers(host,room,box,slice) SELECT ?,s.room,b.id,b.slice FROM boxes b JOIN sessions s ON s.id=b.session WHERE b.id=?`, b.Host, b.ID)
			if err != nil {
				return err
			}
		}
		// Count completed failed creations, not their retry attempts. The generation fences
		// a result that was already in flight when the owner cleared the problem.
		if failure == "" || terminalCreateFailure && runtimeFailure {
			_, err = tx.ExecContext(ctx, `UPDATE hosts SET
				create_failures=CASE WHEN ?='' THEN 0 ELSE create_failures+1 END,
				create_problem=CASE WHEN ?='' THEN CASE WHEN create_problem='create_failed' THEN '' ELSE create_problem END WHEN create_failures+1>=3 THEN 'create_failed' ELSE create_problem END
				WHERE name=? AND create_generation=(SELECT create_generation FROM boxes WHERE id=?)`, failure, failure, b.Host, b.ID)
			if err != nil {
				return err
			}
			if failure != "" {
				var quarantined bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM hosts WHERE name=? AND create_problem!='')`, b.Host).Scan(&quarantined); err != nil {
					return err
				}
				if quarantined {
					if err := detachWaitingCreates(ctx, tx, b.Host); err != nil {
						return err
					}
				}
			}
		}
		if to != state {
			_, err = s.AppendEvent(tx, event)
		}
		return err
	})
}

// BeginSessionStartup records that the agent answered, but its harness is not ready.
// Preserve retry counters and desired state; a concurrent stop or expired admission wins.
// A container made before the session's handoff became due (launchGen is the one it was made for) has the old harness's layout and
// cannot run the new one: it gets no startup time and its stop is requested instead, which the returned bool says. The comparison
// and that choice are in the write that would extend the startup, so a switch cannot land between them.
func (s *Store) BeginSessionStartup(ctx context.Context, b box.Box, launchGen int64, event contract.Event) (bool, error) {
	var obsolete bool
	err := s.Write(ctx, func(tx *sql.Tx) error {
		// The state is read here and not taken from the caller: the agent answers within a tenth of a second of its
		// container starting, so the engine's own step from creating to starting can land between the caller's read and
		// this write. Refusing that hello made the agent exit, and the box then failed with "no hello within 60 s".
		if err := tx.QueryRowContext(ctx, "SELECT state FROM boxes WHERE id=? AND state IN ('creating','starting')", b.ID).Scan(&b.State); err != nil {
			return err
		}
		var handoff int64
		if err := tx.QueryRowContext(ctx, "SELECT handoff FROM sessions WHERE id=?", b.Session).Scan(&handoff); err != nil {
			return err
		}
		if handoff > 0 && launchGen != handoff {
			obsolete = true
			_, err := tx.ExecContext(ctx, "UPDATE boxes SET want='stop' WHERE id=? AND want='run'", b.ID)
			return err
		}
		event.Body = contract.BoxChanged{Box: b.ID, Session: b.Session, Host: b.Host, From: b.State, To: contract.BoxStarting, Reason: box.SessionStartupReason}
		result, err := tx.ExecContext(ctx, "UPDATE boxes SET state='starting',reason=?,updated_at=?,due_at=? WHERE id=? AND state=? AND want='run' AND (due_at=0 OR due_at>?)", box.SessionStartupReason, event.Time.UnixMilli(), event.Time.Add(box.SessionStartupBudget).UnixMilli(), b.ID, b.State, event.Time.UnixMilli())
		if err := noRows(result, err, sql.ErrNoRows); err != nil {
			return err
		}
		_, err = s.AppendEvent(tx, event)
		return err
	})
	return obsolete, err
}

package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// BoxReplacement is a snapshot, not permission to remove anything. A host must
// confirm the stop of every allocation in the snapshot before commit.
type BoxReplacement struct {
	TargetAdmission box.HostAdmission
	Old             box.Box
	Target          contract.HostName
	Profile         contract.ProfileName
	Want            BoxWant
	Handoff, Launch int64
	ComputeOnly     bool
	Interrupted     contract.TurnID
	Model           string
	Allocations     []RetainedAllocation
}

// RetainedAllocation identifies the original route and its ledger entry, not
// just a host name that another machine could inherit.
type RetainedAllocation struct {
	Host         contract.HostName
	Registration int64
	SSH, Slice   string
}

var (
	ErrReplacementStop    = errors.New("the disconnected box has an unfinished turn; request session stop first to abandon that attempt without replaying it")
	ErrReplacementRuntime = errors.New("the runtime must settle the unfinished turn or retire its unbound worker before replacing the box")
	errReplacementChanged = errors.New("replacement snapshot changed")
	ErrReplacementBusy    = errors.New("a turn, job, workflow or operation is still active")
	ErrReplacementLegacy  = errors.New("switch to a non-agy profile and finish any pending handoff before replacing the box")
	ErrReplacementHost    = errors.New("the target must be a different ready host allowed by the room, with agents enabled and no create problem")
	ErrReplacementSource  = errors.New("the old box needs a known, reachable, non-pool host for every allocation; restore host access and retry")
)

func (s *Store) PlanBoxReplacement(ctx context.Context, old box.Box, target contract.HostName) (plan BoxReplacement, ok bool, err error) {
	err = s.Write(ctx, func(tx *sql.Tx) error {
		var err error
		plan, ok, err = s.replacement(ctx, tx, old, target)
		return err
	})
	return
}

// Both preparation and commit use this read under the writer. In particular,
// re-check the room rule and host switches after asynchronous host operations.
func (s *Store) replacement(ctx context.Context, tx *sql.Tx, old box.Box, target contract.HostName) (BoxReplacement, bool, error) {
	p := BoxReplacement{Old: old, Target: target}
	if held, err := retained(ctx, tx, "", old.ID); err != nil || held {
		return p, false, err
	}
	if s.volumeRemovals[old.ID] != nil || old.State != contract.BoxFailed && old.State != contract.BoxStopped && old.State != contract.BoxLost {
		return p, false, nil
	}
	// A parked session worker belongs to its conversation, not the compute box.
	// Only its current generation may stay, and never across an open turn.
	var busy, pending, stoppedAgy, unsafeWorker, eligible bool
	err := tx.QueryRowContext(ctx, `SELECT s.profile,b.want,
 s.shell_jobs>0
 OR EXISTS(SELECT 1 FROM agents WHERE session=s.id AND state='running')
 OR EXISTS(SELECT 1 FROM wf_runs WHERE session=s.id AND state IN ('running','idle'))
 OR EXISTS(SELECT 1 FROM operations WHERE by_kind='session' AND by_id=s.id AND state IN ('approved','running'))
 OR EXISTS(SELECT 1 FROM hostexec_runs x JOIN grants g ON g.id=x.grant_id WHERE g.to_kind='session' AND g.to_id=s.id AND x.ended_at IS NULL),
 s.handoff,b.launch_gen,b.harness='' AND `+computeWorkspace+`,
 EXISTS(SELECT 1 FROM session_handoffs WHERE session=s.id),
 b.state='stopped' AND b.harness='agy' AND b.launch_gen<s.handoff
 AND NOT EXISTS(SELECT 1 FROM box_workspaces WHERE box=b.id AND conversations),
 EXISTS(SELECT 1 FROM runtime_workers w WHERE w.session=s.id AND (
 w.agent<>'' OR EXISTS(SELECT 1 FROM turns t WHERE t.session=s.id AND t.ended_at IS NULL)
 OR NOT EXISTS(SELECT 1 FROM session_conversations c WHERE c.session=s.id AND c.generation=w.generation))),
 EXISTS(SELECT 1 FROM hosts h JOIN host_registrations reg ON reg.host=h.name AND reg.ssh=h.ssh AND reg.closed_at=0 WHERE h.name=? AND h.name<>b.host AND h.state='ready' AND h.create_problem='' AND h.box='' AND h.agents AND NOT h.exec_only
 AND (h.pool<>'' OR NOT EXISTS(SELECT 1 FROM host_rooms WHERE host=h.name) OR EXISTS(SELECT 1 FROM host_rooms WHERE host=h.name AND room=s.room))
 AND (json_array_length(r.only_hosts)=0 OR EXISTS(SELECT 1 FROM json_each(r.only_hosts) WHERE value=coalesce(nullif(h.pool,''),h.name))))
 FROM boxes b JOIN sessions s ON s.id=b.session JOIN rooms r ON r.id=s.room
 WHERE b.id=? AND b.session=? AND s.room=? AND coalesce(b.host,'')=? AND b.image=? AND b.updated_at=? AND b.reason=? AND b.slice=? AND b.created_at=? AND b.state=? AND b.size=? AND b.gpu_gib=? AND b.want IN ('run','stop')
 AND s.state='open' AND s.closed_at IS NULL AND r.state='open' AND r.paused_at IS NULL`, target, old.ID, old.Session, old.Room, old.Host, old.Image, old.Updated.UnixMilli(), old.Reason, old.Slice, old.PlacedAt.UnixMilli(), old.State, old.Size.Name, old.GPU).Scan(&p.Profile, &p.Want, &busy, &p.Handoff, &p.Launch, &p.ComputeOnly, &pending, &stoppedAgy, &unsafeWorker, &eligible)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return p, false, nil
	case err != nil:
		return p, false, err
	case busy:
		return p, false, ErrReplacementBusy
	case pending || p.Handoff < 0 || p.Handoff > 0 && !stoppedAgy:
		return p, false, ErrReplacementLegacy
	case old.Host == "":
		return p, false, ErrReplacementSource
	case unsafeWorker:
		return p, false, ErrReplacementRuntime
	case !eligible:
		return p, false, ErrReplacementHost
	}
	p.TargetAdmission, err = hostAdmission(ctx, tx, target)
	if err != nil {
		return p, false, err
	}
	// Only an explicit stop can abandon a stranded turn. A stopped compute
	// container proves nothing about a private worker on a different machine.
	// The only other local case is the owner's stopped agy→PiG handoff.
	// It must predate that handoff, not consume it while being interrupted.
	var stopped, local bool
	err = tx.QueryRowContext(ctx, `SELECT t.id,t.dispatched_model,t.stop_requested_at IS NOT NULL,
 ((t.harness='pig' AND b.harness='pig' AND ?=0) OR (t.harness='agy' AND b.harness='agy' AND ? AND coalesce(t.started_seq,0) BETWEEN 1 AND ?))
 AND NOT EXISTS(SELECT 1 FROM runtime_admissions WHERE turn=t.id)
 AND NOT EXISTS(SELECT 1 FROM turn_conversations WHERE turn=t.id)
 AND NOT EXISTS(SELECT 1 FROM box_workspaces WHERE box=b.id AND conversations)
 FROM turns t JOIN boxes b ON b.session=t.session WHERE b.id=? AND t.ended_at IS NULL`, p.Handoff, stoppedAgy, p.Handoff, old.ID).Scan(&p.Interrupted, &p.Model, &stopped, &local)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return p, false, err
	case !local:
		return p, false, ErrReplacementRuntime
	case !stopped:
		return p, false, ErrReplacementStop
	}
	// Keep the current slice when a debt names the same host. Never drop a
	// prior retry host from the proof or silently abandon its workspace.
	p.Allocations, err = queryAll(ctx, tx, func(r scanner) (l RetainedAllocation, err error) {
		if err = r.Scan(&l.Host, &l.Slice, &l.Registration, &l.SSH); err == nil && l.Registration == 0 {
			err = ErrReplacementSource
		}
		return
	}, `WITH allocations(host,slice) AS (
 SELECT host,slice FROM boxes WHERE id=?1 UNION ALL SELECT host,slice FROM room_leftovers WHERE box=?1 AND host<>?2)
 SELECT a.host,a.slice,coalesce(reg.id,0),coalesce(reg.ssh,'') FROM allocations a
 LEFT JOIN hosts h ON h.name=a.host AND h.state='ready' AND h.pool=''
 LEFT JOIN host_registrations reg ON reg.host=h.name AND reg.ssh=h.ssh AND reg.closed_at=0 ORDER BY a.host`, old.ID, old.Host)
	return p, err == nil, err
}

// ReplaceBox commits the single active binding, retention inventory, pin and
// notice together. Everything owned by the session (including its conversation,
// branches, retry budget and queued deliveries) stays on that same session.
func (s *Store) ReplaceBox(ctx context.Context, p BoxReplacement, fresh contract.BoxID, event, notice, interrupted contract.Event) (bool, error) {
	var changed bool
	old := p.Old
	check := func(tx *sql.Tx) error {
		current, ok, err := s.replacement(ctx, tx, old, p.Target)
		if err != nil {
			return err
		}
		if !ok || !current.TargetAdmission.Equal(p.TargetAdmission) {
			return errReplacementChanged
		}
		if current.Handoff != p.Handoff || current.Launch != p.Launch || current.ComputeOnly != p.ComputeOnly || current.Interrupted != p.Interrupted || current.Model != p.Model || current.Profile != p.Profile || current.Want != p.Want || !slices.Equal(current.Allocations, p.Allocations) {
			return errReplacementChanged
		}
		return nil
	}
	commit := func(tx *sql.Tx) error {
		retired, err := retained(ctx, tx, "", fresh)
		if err != nil {
			return err
		}
		if retired || fresh == old.ID || fresh == "" {
			return errReplacementChanged
		}
		if ok, err := permitsPlacement(ctx, tx, p.Target); err != nil {
			return err
		} else if !ok {
			return errReplacementChanged
		}
		at := event.Time.UnixMilli()
		for _, a := range p.Allocations {
			if _, err := tx.ExecContext(ctx, `INSERT INTO retained_boxes(host,registration,box,room,session,slice,replacement,retired_at) VALUES(?,?,?,?,?,?,?,?)`, a.Host, a.Registration, old.ID, old.Room, old.Session, a.Slice, fresh, at); err != nil {
				return err
			}
		}
		for _, q := range []string{`DELETE FROM room_leftovers WHERE box=?`, `DELETE FROM box_workspaces WHERE box=?`, `DELETE FROM boxes WHERE id=?`} {
			if _, err := tx.ExecContext(ctx, q, old.ID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO boxes(id,session,host,image,size,state,reason,slice,created_at,updated_at,gpu_gib) VALUES(?,?,?,'',?,'pending','','',?,?,?)`, fresh, old.Session, p.Target, old.Size.Name, at, at, old.GPU); err != nil {
			return err
		}
		event.Body = contract.BoxChanged{Box: fresh, Session: old.Session, Host: p.Target, To: contract.BoxPending}
		if _, err := s.AppendEvent(tx, event); err != nil {
			return err
		}
		if err := s.restartNotice(ctx, tx, notice); err != nil {
			return err
		}
		changed = true
		return nil
	}
	var err error
	if p.Interrupted != "" {
		// EndTurn records uncertain receipts for unacknowledged steers. Even
		// their next wake carries a routing notice, never the old task body.
		out := contract.TurnOutputRequest{Turn: p.Interrupted, Outcome: contract.TurnStopped, Cause: contract.CauseInterrupted, Model: p.Model, Usage: contract.Usage{Model: p.Model}}
		err = s.endTurn(ctx, old.Session, out, interrupted, 0, check, commit)
	} else {
		err = s.Write(ctx, func(tx *sql.Tx) error {
			if err := check(tx); err != nil {
				return err
			}
			return commit(tx)
		})
	}
	if errors.Is(err, errReplacementChanged) || errors.Is(err, ErrTurnConflict) {
		return false, nil
	}
	return changed && err == nil, err
}

package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// AgyCutover is the one-time move of Antigravity out of boxes. From its start no box runs a legacy agy CLI again: legacy agy
// boxes take no turn and get no agy mounts, and the legacy account switch is refused. It is never undone, and it changes
// no saved data: every account, sign-in and copy stays where it is. Verified covers only the registrations under
// Dyna's control when it checked. Earlier machines are outside reach, never verified. A returning machine must
// prove its own registration before it can take work.
type AgyCutover struct {
	ID       string
	Verified bool
}

// HostRegistration is one registration of a host in the ledger: a host added, or its SSH target changed, opens one, and
// its removal or the change closes it. Rows are never removed and a closed one never reopens, so a name used again is a
// new registration. Origin is "live" for a registration the ledger saw begin, "seeded" for one a store upgraded to the
// ledger already had.
type HostRegistration struct {
	ID       int64
	Host     contract.HostName
	SSH      string
	Origin   string
	Closed   bool
	ExecOnly bool // Current role, only for an open registration.
}

// HostRegistrationSnapshot is every registration and the ledger's revision, read at once. The revision counts the
// registrations opened and closed, so it moves on every change to the ledger and never goes back.
type HostRegistrationSnapshot struct {
	Revision      int64
	Registrations []HostRegistration
}

// Open are the registrations still open: the hosts registered now.
func (s HostRegistrationSnapshot) Open() []HostRegistration {
	return slices.DeleteFunc(slices.Clone(s.Registrations), func(r HostRegistration) bool { return r.Closed })
}

// AgyHostEvidence is what a read-only inspection of one open registration found: verified, or not and why. Verified says no
// legacy agy program there has access to a sign-in; Retained are the box namespaces there that still hold legacy agy state,
// each whole and inert, which the cutover reserves and nothing touches again. Host is the registration's, for the owner to
// read.
type AgyHostEvidence struct {
	Registration int64
	Host         contract.HostName
	Verified     bool
	Detail       string
	Stage        string // fixed failure code, for diagnostics only
	Elapsed      time.Duration
	Retained     []box.RetainedNamespace
}

// HostRegistrations reads the ledger.
func (s *Store) HostRegistrations(ctx context.Context) (HostRegistrationSnapshot, error) {
	tx, err := s.Read().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return HostRegistrationSnapshot{}, err
	}
	defer tx.Rollback()
	return hostRegistrations(ctx, tx)
}

// Each registration contributes one opening and, if closed, one closing.
// SQLite can count the table directly and visit just the open partial index
// for the subtraction. Registration IDs need not be contiguous.
const hostLedgerRevision = `2*(SELECT count(*) FROM host_registrations)
	- (SELECT count(*) FROM host_registrations INDEXED BY host_registrations_open WHERE closed_at=0)`

func hostRegistrations(ctx context.Context, q sqlQuery) (HostRegistrationSnapshot, error) {
	var out HostRegistrationSnapshot
	if err := q.QueryRowContext(ctx, "SELECT "+hostLedgerRevision).Scan(&out.Revision); err != nil {
		return out, err
	}
	var err error
	out.Registrations, err = queryAll(ctx, q, func(rows scanner) (r HostRegistration, err error) {
		err = rows.Scan(&r.ID, &r.Host, &r.SSH, &r.Origin, &r.Closed, &r.ExecOnly)
		return
	}, `SELECT r.id,r.host,r.ssh,r.origin,r.closed_at>0,r.closed_at=0 AND coalesce(h.exec_only,1)
		FROM host_registrations r LEFT JOIN hosts h ON r.closed_at=0 AND h.name=r.host AND h.ssh=r.ssh ORDER BY r.id`)
	return out, err
}

// AgyInspectionCurrent checks the read-only batch in one snapshot, without
// reloading historical registrations or starting an activation.
func (s *Store) AgyInspectionCurrent(ctx context.Context, revision int64) (bool, error) {
	var current bool
	err := s.Read().QueryRowContext(ctx, "SELECT "+hostLedgerRevision+"=? AND NOT EXISTS(SELECT 1 FROM agy_cutover)", revision).Scan(&current)
	return current, err
}

// AgyCutover reads the cutover; ok is false before it starts.
func (s *Store) AgyCutover(ctx context.Context) (cutover AgyCutover, ok bool, err error) {
	err = s.read.QueryRowContext(ctx, "SELECT id,state='verified' FROM agy_cutover WHERE one=1").Scan(&cutover.ID, &cutover.Verified)
	if errors.Is(err, sql.ErrNoRows) {
		return AgyCutover{}, false, nil
	}
	return cutover, err == nil, err
}

// BoxCutover pins the legacy mount decision through the host launch. The
// caller releases it after the final start; no database transaction spans I/O.
func (s *Store) BoxCutover(ctx context.Context) (string, func(), error) {
	s.agyStarts.RLock()
	s.agyLaunches.Add(1)
	held, _, err := s.AgyCutover(ctx)
	if err != nil {
		s.agyStarts.RUnlock()
		return "", nil, err
	}
	return held.ID, s.agyStarts.RUnlock, nil
}

// AgyAdmission is what a managed operation on host may touch: the host's one open registration and its SSH destination,
// the cutover if begun, and every namespace retained there, which nothing touches. A mutating operation counts as a
// launch, and the cutover cannot begin until its release, which it must call: it could give a legacy agy program a sign-in
// the cutover's inspection never saw. A read, which only places or checks, is a snapshot that the cutover may cross, so a
// long build or heartbeat never refuses it. Engine says the host may be the engine's own machine, as it is until this
// process identifies it otherwise, where only a fresh proof of the engine's provider runtime tells it apart from legacy agy
// (AgyReproof). A host with no open registration is an error.
func (s *Store) AgyAdmission(ctx context.Context, host contract.HostName, mutate bool) (box.AgyAdmission, func(), error) {
	release := func() {}
	if mutate {
		s.agyStarts.RLock()
		s.agyLaunches.Add(1)
		release = s.agyStarts.RUnlock
	}
	tx, err := s.Read().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		release()
		return box.AgyAdmission{}, nil, err
	}
	defer tx.Rollback()
	admission, err := agyAdmission(ctx, tx, host)
	if err != nil {
		release()
		return box.AgyAdmission{}, nil, err
	}
	return admission, release, nil
}

func agyAdmission(ctx context.Context, tx sqlQuery, host contract.HostName) (out box.AgyAdmission, err error) {
	err = tx.QueryRowContext(ctx, "SELECT r.id,r.ssh,coalesce((SELECT id FROM agy_cutover WHERE one=1),''),h.engine_host IS NOT 0,h.exec_only FROM host_registrations r JOIN hosts h ON h.name=r.host AND h.ssh=r.ssh WHERE r.host=? AND r.closed_at=0 AND r.ssh!=''", host).Scan(&out.Registration, &out.Destination, &out.Cutover, &out.Engine, &out.ExecOnly)
	if errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("host %s: %w", host, ErrNotFound)
	}
	if err != nil {
		return out, err
	}
	out.Retained, err = queryAll(ctx, tx, func(rows scanner) (ns box.RetainedNamespace, err error) {
		err = rows.Scan(&ns.Box, &ns.Epoch, &ns.Digest)
		return
	}, "SELECT box,epoch,digest FROM retained_boxes WHERE host=? ORDER BY box", host)
	return out, err
}

// AgyReproof is the durable half of telling the engine's own Antigravity runtime apart from legacy agy on the engine's
// machine, when that machine is also a compute host: the verified cutover, the host ledger's revision, that host's open
// registration, and the published Antigravity activation with the activation revision it was read at. A zero Activation
// permits no exception on this host, so the inspection is the ordinary strict one. The value is
// comparable: one read before an inspection and one after must be equal.
type AgyReproof struct {
	Cutover      string
	Ledger       int64
	Registration int64
	Activation   private.Activation
	Revision     int64
}

// AgyReproof reads what an inspection of the engine's machine under admission may rely on. Any doubt is an error, which
// keeps the host unproven: the cutover is not admission's, its registration is no longer open at its destination, or an
// exception would rely on ambiguous host identity. Unidentified compute hosts must pass the strict scan before identification.
func (s *Store) AgyReproof(ctx context.Context, admission box.AgyAdmission) (AgyReproof, error) {
	tx, err := s.Read().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return AgyReproof{}, err
	}
	defer tx.Rollback()
	return agyReproof(ctx, tx, admission)
}

func agyReproof(ctx context.Context, q sqlQuery, admission box.AgyAdmission) (AgyReproof, error) {
	out := AgyReproof{Registration: admission.Registration}
	var verified bool
	if err := q.QueryRowContext(ctx, "SELECT id,state='verified',"+hostLedgerRevision+" FROM agy_cutover WHERE one=1").Scan(&out.Cutover, &verified, &out.Ledger); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return AgyReproof{}, err
	}
	if out.Cutover == "" || out.Cutover != admission.Cutover {
		return AgyReproof{}, errors.New("the Antigravity cutover is not the one the host was admitted under")
	}
	var engine sql.NullBool
	var candidates int
	err := q.QueryRowContext(ctx, `SELECT h.engine_host,(SELECT count(*) FROM hosts WHERE engine_host IS NOT 0)
		FROM host_registrations r JOIN hosts h ON h.name=r.host
		WHERE r.id=? AND r.closed_at=0 AND r.ssh=? AND h.ssh=r.ssh AND NOT h.exec_only`, admission.Registration, admission.Destination).Scan(&engine, &candidates)
	if errors.Is(err, sql.ErrNoRows) {
		return AgyReproof{}, errors.New("the host's registration changed")
	}
	if err != nil {
		return AgyReproof{}, err
	}
	if out.Revision, err = activationRevision(ctx, q); err != nil {
		return AgyReproof{}, err
	}
	row, err := scanActivation(q.QueryRowContext(ctx, "SELECT "+activationColumns+" FROM provider_activations WHERE provider=?", contract.ProviderAgy))
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return AgyReproof{}, err
	}
	if !verified || row.State != contract.ProviderActive || row.Account == "" || row.Live != row.Activation || row.Attempt != (private.Activation{}) {
		return out, nil
	}
	// At startup every host is unidentified. MachineID itself needs this
	// admission, so never ask for a local boot just to identify a remote.
	if !engine.Valid {
		return out, nil
	}
	if !engine.Bool || candidates != 1 {
		return AgyReproof{}, errors.New("the engine's machine is not known to be exactly this host")
	}

	out.Activation = row.Activation
	return out, nil
}

// HoldAgyOnEngineHost holds a published Antigravity activation at engine start when a host was last known as, or never
// told apart from, the engine's own machine. Its runtime's proof lived only in the stopped engine, and only a fresh start
// makes one, so the owner runs the activation again; its runtime record and every sign-in stay. It runs before the hosts'
// identities are reset.
func (s *Store) HoldAgyOnEngineHost(ctx context.Context, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "UPDATE provider_activations SET state=?,detail=?,updated_at=? WHERE provider=? AND state IN (?,?) AND EXISTS (SELECT 1 FROM hosts WHERE engine_host IS NOT 0)",
			contract.ProviderHeld, "the engine restarted, and its Antigravity runtime shares a machine with compute, which only a fresh start can prove; run the activation again", now.UnixMilli(),
			contract.ProviderAgy, contract.ProviderActive, contract.ProviderDraining)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			return err
		}
		_, err = bumpActivation(ctx, tx, false)
		return err
	})
}

// ErrAgyCutoverImpossible says the cutover cannot be verified now, so it is not begun: nothing was changed.
var ErrAgyCutoverImpossible = errors.New("the Antigravity cutover cannot be verified")

// AgyCutoverPossible is the store's half of the check before the cutover begins, read-only: every registered host is ready,
// so none is mid-provisioning, draining or out of reach, and none is a paid pool node or the engine's own host.
// It answers nil once the cutover is verified. A refusal wraps ErrAgyCutoverImpossible and names each reason. Hosts the installation had before
// its ledger began, and registrations since ended, are outside Dyna's reach: they never refuse the cutover, and it never
// counts them verified (AgyUnproven).
func (s *Store) AgyCutoverPossible(ctx context.Context) error {
	tx, err := s.Read().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var verified bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM agy_cutover WHERE state='verified')").Scan(&verified); err != nil || verified {
		return err
	}
	return agyCutoverPossible(ctx, tx)
}

func agyCutoverPossible(ctx context.Context, q sqlQuery) error {
	var reasons []string
	unready, err := listIDs[contract.HostName](ctx, q, "SELECT name FROM hosts WHERE state!=? ORDER BY name", box.HostReady)
	if err != nil {
		return err
	}
	for _, host := range unready {
		reasons = append(reasons, fmt.Sprintf("host %s is not ready; it must be ready or removed first", host))
	}
	// An unfinished inventory prevents even a clean paid node from draining on idle.
	nodes, err := listIDs[contract.HostName](ctx, q, "SELECT name FROM hosts WHERE pool!='' ORDER BY name")
	if err != nil {
		return err
	}
	for _, host := range nodes {
		reasons = append(reasons, fmt.Sprintf("pool node %s could keep incurring charges during verification; let it drain first", host))
	}
	// The engine runs the activated account's Antigravity runtime itself, with the agy program and the account's sign-in
	// mounted. On a host it shares with boxes, every later check of that host finds them and stops its boxes, until a
	// reviewed check tells the engine's own runtime apart. A host not yet checked may be the engine's.
	shared, err := listIDs[contract.HostName](ctx, q, "SELECT name FROM hosts WHERE engine_host IS NOT 0 ORDER BY name")
	if err != nil {
		return err
	}
	for _, host := range shared {
		reasons = append(reasons, fmt.Sprintf("host %s is the engine's own host, or not known not to be, and the engine's Antigravity runtime would share it with boxes, which then could not start", host))
	}
	if len(reasons) > 0 {
		return fmt.Errorf("%w: %s", ErrAgyCutoverImpossible, strings.Join(reasons, "; "))
	}
	return nil
}

// AgyUnproven are the hosts outside Dyna's reach, which the cutover records unproven: each ended registration, and the hosts
// before the ledger began on a store that predates it. Their machines may still hold a legacy sign-in copy or run a legacy
// agy program; Dyna places nothing there, and a machine that comes back is a new registration, inspected before any use.
func (s *Store) AgyUnproven(ctx context.Context) ([]HostRegistration, bool, error) {
	return agyUnproven(ctx, s.Read())
}

func agyUnproven(ctx context.Context, q sqlQuery) (closed []HostRegistration, partial bool, err error) {
	if err := q.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM meta WHERE key='host_ledger' AND value='partial')").Scan(&partial); err != nil {
		return nil, false, err
	}
	snapshot, err := hostRegistrations(ctx, q)
	return slices.DeleteFunc(snapshot.Registrations, func(r HostRegistration) bool { return !r.Closed }), partial, err
}

// AgyRetained is a box namespace the cutover reserves: legacy agy state, whole and inert, on an open registration, with the
// room and session it belonged to.
type AgyRetained struct {
	Host         contract.HostName
	Registration int64
	Namespace    box.RetainedNamespace
	Room         contract.RoomID
	Session      contract.SessionID
	Slice        string
}

// AgyCutoverPlan is the read-only inspection the cutover begins on: the ledger snapshot it was made on, its evidence, and
// the namespaces it reserves. Only PlanAgyCutover makes one.
type AgyCutoverPlan struct {
	Snapshot HostRegistrationSnapshot
	Evidence []AgyHostEvidence
	Retained []AgyRetained
	launches int64
}

// PlanAgyCutover is everything before the cutover begins, read-only, for the preview and for BeginAgyCutover. Once
// AgyCutoverPossible holds, inspect takes evidence on a snapshot of the ledger with no transaction open; it must be exactly
// one verified entry for each open registration, and every namespace it retains must belong to no session's current box,
// be owned by a record of its host, and be on a host that is no pool node, which would then be kept, and charged for,
// for good. No box launch may be under way when the inspection starts. A refusal wraps ErrAgyCutoverImpossible.
func (s *Store) PlanAgyCutover(ctx context.Context, inspect func(context.Context, HostRegistrationSnapshot) ([]AgyHostEvidence, error)) (AgyCutoverPlan, error) {
	if !s.agyStarts.TryLock() {
		return AgyCutoverPlan{}, fmt.Errorf("%w: a box is starting; run the activation again once it has started", ErrAgyCutoverImpossible)
	}
	plan := AgyCutoverPlan{launches: s.agyLaunches.Load()}
	s.agyStarts.Unlock()
	if s.hostSetups.Load() != 0 {
		return AgyCutoverPlan{}, fmt.Errorf("%w: host setup is in progress", ErrAgyCutoverImpossible)
	}
	if err := s.AgyCutoverPossible(ctx); err != nil {
		return AgyCutoverPlan{}, err
	}
	var err error
	if plan.Snapshot, err = s.HostRegistrations(ctx); err != nil {
		return AgyCutoverPlan{}, err
	}
	if plan.Evidence, err = inspect(ctx, plan.Snapshot); err != nil {
		return AgyCutoverPlan{}, fmt.Errorf("%w: the read-only inspection failed: %v", ErrAgyCutoverImpossible, err)
	}
	if problems := agyEvidenceProblems(plan.Snapshot.Open(), plan.Evidence); len(problems) > 0 {
		return AgyCutoverPlan{}, fmt.Errorf("%w: a legacy agy program may still have access to a sign-in: %s", ErrAgyCutoverImpossible, strings.Join(problems, "; "))
	}
	plan.Retained, err = agyRetained(ctx, s.Read(), plan.Evidence)
	return plan, err
}

// agyRetained resolves each retained namespace of evidence to the record that owns it on its host: a retained box, a
// cleanup debt, or a deleted box. Ownership is host-local, but the veto on a live box ID is global:
// a create retry can leave a namespace on one host while the session uses the same ID on another.
func agyRetained(ctx context.Context, q sqlQuery, evidence []AgyHostEvidence) ([]AgyRetained, error) {
	var out []AgyRetained
	var problems []string
	for _, e := range evidence {
		for _, ns := range e.Retained {
			r := AgyRetained{Host: e.Host, Registration: e.Registration, Namespace: ns}
			var current, closing string
			err := q.QueryRowContext(ctx, `SELECT
				coalesce((SELECT s.name FROM boxes b JOIN sessions s ON s.id=b.session WHERE b.id=?2 AND b.state!='deleted' AND s.closed_at IS NULL),''),
				coalesce((SELECT s.name FROM boxes b JOIN sessions s ON s.id=b.session WHERE b.id=?2 AND b.state!='deleted' AND s.closed_at IS NOT NULL),''),
				coalesce((SELECT room FROM retained_boxes WHERE host=h.name AND box=?2),(SELECT room FROM room_leftovers WHERE host=h.name AND box=?2 LIMIT 1),(SELECT s.room FROM boxes b JOIN sessions s ON s.id=b.session WHERE b.id=?2 AND b.host=h.name AND b.state='deleted'),''),
				coalesce((SELECT session FROM retained_boxes WHERE host=h.name AND box=?2),(SELECT session FROM boxes WHERE id=?2 AND host=h.name AND state='deleted'),''),
				coalesce((SELECT slice FROM retained_boxes WHERE host=h.name AND box=?2),(SELECT slice FROM room_leftovers WHERE host=h.name AND box=?2 LIMIT 1),(SELECT slice FROM boxes WHERE id=?2 AND host=h.name AND state='deleted'),'')
				FROM hosts h WHERE h.name=?1`, e.Host, ns.Box).Scan(&current, &closing, &r.Room, &r.Session, &r.Slice)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				problems = append(problems, fmt.Sprintf("host %s is no longer registered", e.Host))
			case err != nil:
				return nil, err
			case current != "":
				problems = append(problems, fmt.Sprintf("session %s's workspace %s on host %s holds legacy agy state; move the session to a non-agy profile and replace its box with a fresh one first, which keeps the old workspace untouched", current, ns.Box, e.Host))
			case closing != "":
				problems = append(problems, fmt.Sprintf("closed session %s's workspace %s on host %s holds legacy agy state and is still being closed; run the activation again once its close ends", closing, ns.Box, e.Host))
			case r.Room == "":
				problems = append(problems, fmt.Sprintf("workspace %s on host %s holds legacy agy state, and no record of Dyna's owns it", ns.Box, e.Host))
			default:
				out = append(out, r)
			}
		}
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrAgyCutoverImpossible, strings.Join(problems, "; "))
	}
	return out, nil
}

// BeginAgyCutover starts the cutover on plan under a fresh id, or returns the one already started. No box launch may have
// begun since the plan's inspection started, nor be under way, so none can give a legacy agy program a sign-in unseen. In
// its own transaction it checks again that the cutover is possible, the ledger is still at the plan's revision and each
// retained namespace still resolves as planned; it then reserves each for good in retained_boxes, records every host
// outside reach as unproven, and holds Antigravity: its row in provider_activations holds every agy session's work until
// an account is activated, and the revision moves, so an admission read before the cutover is stale after it. Any refusal
// wraps ErrAgyCutoverImpossible and changes nothing.
func (s *Store) BeginAgyCutover(ctx context.Context, plan AgyCutoverPlan, now time.Time) (AgyCutover, error) {
	// Placement reads the current fence under admission and keeps it through
	// the allocation write. Never turn that read into a pre-hold decision
	// followed by a post-hold allocation, or wait on host I/O here.
	if !s.admission.TryLock() {
		return AgyCutover{}, fmt.Errorf("%w: host placement is in progress; run the activation again", ErrAgyCutoverImpossible)
	}
	defer s.admission.Unlock()
	if !s.agyStarts.TryLock() {
		return AgyCutover{}, fmt.Errorf("%w: a box is starting; run the activation again once it has started", ErrAgyCutoverImpossible)
	}
	defer s.agyStarts.Unlock()
	if s.hostSetups.Load() != 0 {
		return AgyCutover{}, fmt.Errorf("%w: host setup is in progress", ErrAgyCutoverImpossible)
	}
	if s.agyLaunches.Load() != plan.launches {
		return AgyCutover{}, fmt.Errorf("%w: a box started during the inspection or host setup began; run the activation again", ErrAgyCutoverImpossible)
	}
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return AgyCutover{}, err
	}
	var cutover AgyCutover
	err := s.Write(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, "SELECT id,state='verified' FROM agy_cutover WHERE one=1").Scan(&cutover.ID, &cutover.Verified)
		if err == nil || !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := agyCutoverPossible(ctx, tx); err != nil {
			return err
		}
		var revision int64
		if err := tx.QueryRowContext(ctx, "SELECT "+hostLedgerRevision).Scan(&revision); err != nil {
			return err
		} else if revision != plan.Snapshot.Revision {
			return fmt.Errorf("%w: hosts changed during the inspection; run the activation again", ErrAgyCutoverImpossible)
		}
		if retained, err := agyRetained(ctx, tx, plan.Evidence); err != nil {
			return err
		} else if !slices.Equal(retained, plan.Retained) {
			return fmt.Errorf("%w: the workspaces that hold legacy agy state changed during the inspection; run the activation again", ErrAgyCutoverImpossible)
		}
		cutover = AgyCutover{ID: "agycut_" + hex.EncodeToString(raw[:])}
		at := now.UnixMilli()
		if _, err := tx.ExecContext(ctx, "INSERT INTO agy_cutover(one,id,state,started_at,verified_at,begin_ledger) VALUES(1,?,'held',?,0,?)", cutover.ID, at, revision); err != nil {
			return err
		}
		for _, r := range plan.Retained {
			if _, err := tx.ExecContext(ctx, `INSERT INTO retained_boxes(host,registration,box,room,session,slice,replacement,retired_at,epoch,digest,cutover) VALUES(?,?,?,?,?,?,'',?,?,?,?)
				ON CONFLICT(host,box) DO UPDATE SET epoch=excluded.epoch,digest=excluded.digest,cutover=excluded.cutover`, r.Host, r.Registration, r.Namespace.Box, r.Room, r.Session, r.Slice, at, r.Namespace.Epoch, r.Namespace.Digest, cutover.ID); err != nil {
				return err
			}
			// The reservation takes over the debt: nothing cleans the namespace up again.
			if _, err := tx.ExecContext(ctx, "DELETE FROM room_leftovers WHERE host=? AND box=?", r.Host, r.Namespace.Box); err != nil {
				return err
			}
		}
		closed, partial, err := agyUnproven(ctx, tx)
		if err != nil {
			return err
		}
		if partial {
			closed = append(closed, HostRegistration{})
		}
		for _, r := range closed {
			if _, err := tx.ExecContext(ctx, "INSERT INTO agy_cutover_hosts(cutover,registration,host,verified,detail,at) VALUES(?,?,?,0,?,?)", cutover.ID, r.ID, r.Host, agyOutsideReach, at); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO provider_activations(provider,account,generation,state,target,attempt,live_account,live_generation,detail,updated_at) VALUES(?,'',0,?,'',0,'',0,?,?) ON CONFLICT(provider) DO NOTHING", contract.ProviderAgy, contract.ProviderHeld, "Antigravity moved out of boxes; it serves nothing until an account is activated", at); err != nil {
			return err
		}
		_, err = bumpActivation(ctx, tx, false)
		return err
	})
	return cutover, err
}

// agyOutsideReach is the verdict the cutover records for a host outside Dyna's reach.
const agyOutsideReach = "outside reach: unproven"

// agyEvidenceProblems says why evidence does not verify the open registrations: an entry missing, repeated, unverified or
// for a registration not open. None when it does.
func agyEvidenceProblems(open []HostRegistration, evidence []AgyHostEvidence) (problems []string) {
	seen := map[int64]bool{}
	for _, e := range evidence {
		switch {
		case seen[e.Registration]:
			problems = append(problems, fmt.Sprintf("registration %d of host %s was reported twice", e.Registration, e.Host))
		case !slices.ContainsFunc(open, func(r HostRegistration) bool { return r.ID == e.Registration && r.Host == e.Host }):
			problems = append(problems, fmt.Sprintf("registration %d of host %s is not open", e.Registration, e.Host))
		case !e.Verified:
			problems = append(problems, fmt.Sprintf("host %s (registration %d): %s", e.Host, e.Registration, e.Detail))
		}
		seen[e.Registration] = true
	}
	for _, r := range open {
		if !seen[r.ID] {
			problems = append(problems, fmt.Sprintf("host %s (registration %d) was not inspected", r.Host, r.ID))
		}
	}
	if len(open) == 0 {
		problems = append(problems, "there is no host to inspect")
	}
	return problems
}

// RecordAgyEvidence records one verification of the held cutover and marks it verified when it holds, in one transaction:
// the ledger is still at revision, the snapshot the inspection was made on; the cutover is still possible; no registration
// open when it began has ended; the evidence is exactly one verified entry for each open registration; and each retains
// exactly the namespaces the cutover reserved there, nothing new, missing or changed. It returns the reasons it was not
// verified, none when it was. The evidence is kept for the owner either way.
func (s *Store) RecordAgyEvidence(ctx context.Context, cutover string, revision int64, evidence []AgyHostEvidence, now time.Time) (problems []string, err error) {
	err = s.Write(ctx, func(tx *sql.Tx) error {
		problems = nil
		snapshot, err := hostRegistrations(ctx, tx)
		if err != nil {
			return err
		}
		var original sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT begin_ledger FROM agy_cutover WHERE id=? AND state='held'", cutover).Scan(&original); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if original.Valid && snapshot.Revision != original.Int64 {
			problems = append(problems, "hosts changed since the cutover began")
		}
		if snapshot.Revision != revision {
			problems = append(problems, "hosts changed during the verification; run the activation again")
		}
		if err := agyCutoverPossible(ctx, tx); err != nil {
			problems = append(problems, err.Error())
		}
		problems = append(problems, agyEvidenceProblems(snapshot.Open(), evidence)...)
		for _, r := range snapshot.Registrations {
			var recorded bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM agy_cutover_hosts WHERE cutover=? AND registration=?)", cutover, r.ID).Scan(&recorded); err != nil {
				return err
			}
			if r.Closed && !recorded {
				problems = append(problems, fmt.Sprintf("registration %d of host %s ended during the cutover", r.ID, r.Host))
			}
		}
		for _, e := range evidence {
			reserved, err := queryAll(ctx, tx, func(rows scanner) (ns box.RetainedNamespace, err error) {
				err = rows.Scan(&ns.Box, &ns.Epoch, &ns.Digest)
				return
			}, "SELECT box,epoch,digest FROM retained_boxes WHERE host=? AND cutover=? ORDER BY box", e.Host, cutover)
			if err != nil {
				return err
			}
			if !slices.Equal(reserved, e.Retained) {
				problems = append(problems, fmt.Sprintf("host %s (registration %d): the workspaces holding legacy agy state are not exactly those the cutover reserved", e.Host, e.Registration))
			}
		}
		for _, e := range evidence {
			if _, err := tx.ExecContext(ctx, "INSERT INTO agy_cutover_hosts(cutover,registration,host,verified,detail,at) VALUES(?,?,?,?,?,?) ON CONFLICT(cutover,registration) DO UPDATE SET verified=excluded.verified,detail=excluded.detail,at=excluded.at", cutover, e.Registration, e.Host, e.Verified, e.Detail, now.UnixMilli()); err != nil {
				return err
			}
		}
		if len(problems) > 0 {
			return nil
		}
		result, err := tx.ExecContext(ctx, "UPDATE agy_cutover SET state='verified',verified_at=? WHERE one=1 AND id=? AND state='held'", now.UnixMilli(), cutover)
		return noRows(result, err, ErrNotFound)
	})
	return problems, err
}

// LegacyAgyBoxes counts the boxes that may still run a legacy agy CLI: an agy harness or agy mounts, and not stopped.
func (s *Store) LegacyAgyBoxes(ctx context.Context) (n int, err error) {
	err = s.read.QueryRowContext(ctx, "SELECT COUNT(*) FROM boxes WHERE (harness=? OR agy=1) AND state NOT IN (?,?,?)", contract.HarnessAgy, contract.BoxStopped, contract.BoxDeleted, contract.BoxFailed).Scan(&n)
	return n, err
}

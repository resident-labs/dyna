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
)

// AgyCutover is the one-time move of Antigravity out of boxes. From its start no box runs a legacy agy CLI again: legacy agy
// boxes take no turn and get no agy mounts, and the legacy account switch is refused. It is never undone, and it changes
// no saved data: every account, sign-in and copy stays where it is. Verified says a read-only verification found no legacy
// agy program with access to a sign-in on any registration of any host the installation ever had, which the first
// activation of an Antigravity account needs.
type AgyCutover struct {
	ID       string
	Verified bool
}

// HostRegistration is one registration of a host in the ledger: a host added, or its SSH target changed, opens one, and
// its removal or the change closes it. Rows are never removed and a closed one never reopens, so a name used again is a
// new registration. Origin is "live" for a registration the ledger saw begin, "seeded" for one a store upgraded to the
// ledger already had.
type HostRegistration struct {
	ID     int64
	Host   contract.HostName
	SSH    string
	Origin string
	Closed bool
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

// AgyHostEvidence is what a read-only inspection of one open registration found: verified, or not and why. Host and SSH
// are the registration's, for the owner to read.
type AgyHostEvidence struct {
	Registration int64
	Host         contract.HostName
	Verified     bool
	Detail       string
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

func hostRegistrations(ctx context.Context, q sqlQuery) (HostRegistrationSnapshot, error) {
	registrations, err := queryAll(ctx, q, func(rows scanner) (r HostRegistration, err error) {
		err = rows.Scan(&r.ID, &r.Host, &r.SSH, &r.Origin, &r.Closed)
		return
	}, "SELECT id,host,ssh,origin,closed_at>0 FROM host_registrations ORDER BY id")
	out := HostRegistrationSnapshot{Registrations: registrations}
	for _, r := range registrations {
		out.Revision++
		if r.Closed {
			out.Revision++
		}
	}
	return out, err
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

// ErrAgyCutoverImpossible says the cutover cannot be verified now, so it is not begun: nothing was changed.
var ErrAgyCutoverImpossible = errors.New("the Antigravity cutover cannot be verified")

// AgyCutoverPossible is the store's half of the check before the cutover begins, read-only: the ledger reaches back to the
// store's creation, no registration was ever closed (nothing can account for a closed one yet), every registered host is
// ready, so none is mid-provisioning, draining or out of reach, and none is the engine's own host. It answers nil once the cutover is verified. A refusal
// wraps ErrAgyCutoverImpossible and names each reason.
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
	var partial bool
	if err := q.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM meta WHERE key='host_ledger' AND value='partial')").Scan(&partial); err != nil {
		return err
	}
	if partial {
		reasons = append(reasons, "this installation's host ledger began after its first hosts, so a host it had before then may still give a legacy agy program a sign-in, and no check of today's hosts can rule that out: the host history needs an explicit reconciliation, which Dyna cannot record yet")
	}
	snapshot, err := hostRegistrations(ctx, q)
	if err != nil {
		return err
	}
	for _, r := range snapshot.Registrations {
		if r.Closed {
			reasons = append(reasons, fmt.Sprintf("registration %d of host %s ended, and nothing can account for what its machine kept yet", r.ID, r.Host))
		}
	}
	unready, err := listIDs[contract.HostName](ctx, q, "SELECT name FROM hosts WHERE state!=? ORDER BY name", box.HostReady)
	if err != nil {
		return err
	}
	for _, host := range unready {
		reasons = append(reasons, fmt.Sprintf("host %s is not ready; it must be ready or removed first", host))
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

// BeginAgyCutover starts the cutover under a fresh id, or returns the one already started. Before a first start, once
// AgyCutoverPossible holds, inspect takes read-only evidence on a snapshot of the ledger, with no transaction open, and the evidence must be exactly one
// verified entry for each open registration. No box launch may be under way when the inspection starts or when the cutover
// starts, nor begin in between, so none can give a legacy agy program a sign-in unseen. The start then checks again, in
// its own transaction, that the cutover is possible and the ledger is still at the snapshot's revision. Any refusal wraps
// ErrAgyCutoverImpossible and changes nothing. Starting it governs Antigravity: its row in provider_activations holds every
// agy session's work until an account is activated, and the revision moves, so an admission read before the cutover is
// stale after it.
func (s *Store) BeginAgyCutover(ctx context.Context, inspect func(context.Context, HostRegistrationSnapshot) ([]AgyHostEvidence, error), now time.Time) (AgyCutover, error) {
	if current, begun, err := s.AgyCutover(ctx); err != nil || begun {
		return current, err
	}
	launching := fmt.Errorf("%w: a box is starting; run the activation again once it has started", ErrAgyCutoverImpossible)
	if !s.agyStarts.TryLock() {
		return AgyCutover{}, launching
	}
	launches := s.agyLaunches.Load()
	s.agyStarts.Unlock()
	if err := s.AgyCutoverPossible(ctx); err != nil {
		return AgyCutover{}, err
	}
	snapshot, err := s.HostRegistrations(ctx)
	if err != nil {
		return AgyCutover{}, err
	}
	evidence, err := inspect(ctx, snapshot)
	if err != nil {
		return AgyCutover{}, fmt.Errorf("%w: the read-only inspection failed: %v", ErrAgyCutoverImpossible, err)
	}
	if problems := agyEvidenceProblems(snapshot.Open(), evidence); len(problems) > 0 {
		return AgyCutover{}, fmt.Errorf("%w: a legacy agy program may still have access to a sign-in: %s", ErrAgyCutoverImpossible, strings.Join(problems, "; "))
	}
	if !s.agyStarts.TryLock() {
		return AgyCutover{}, launching
	}
	defer s.agyStarts.Unlock()
	if s.agyLaunches.Load() != launches {
		return AgyCutover{}, fmt.Errorf("%w: a box started during the inspection; run the activation again", ErrAgyCutoverImpossible)
	}
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return AgyCutover{}, err
	}
	var cutover AgyCutover
	err = s.Write(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, "SELECT id,state='verified' FROM agy_cutover WHERE one=1").Scan(&cutover.ID, &cutover.Verified)
		if err == nil || !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := agyCutoverPossible(ctx, tx); err != nil {
			return err
		}
		if current, err := hostRegistrations(ctx, tx); err != nil {
			return err
		} else if current.Revision != snapshot.Revision {
			return fmt.Errorf("%w: hosts changed during the inspection; run the activation again", ErrAgyCutoverImpossible)
		}
		cutover = AgyCutover{ID: "agycut_" + hex.EncodeToString(raw[:])}
		if _, err := tx.ExecContext(ctx, "INSERT INTO agy_cutover(one,id,state,started_at,verified_at) VALUES(1,?,'held',?,0)", cutover.ID, now.UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO provider_activations(provider,account,generation,state,target,attempt,live_account,live_generation,detail,updated_at) VALUES(?,'',0,?,'',0,'',0,?,?) ON CONFLICT(provider) DO NOTHING", contract.ProviderAgy, contract.ProviderHeld, "Antigravity moved out of boxes; it serves nothing until an account is activated", now.UnixMilli()); err != nil {
			return err
		}
		_, err = bumpActivation(ctx, tx, false)
		return err
	})
	return cutover, err
}

// agyEvidenceProblems says why evidence does not verify the open registrations: an entry missing, repeated, unverified or
// for a registration not open. None when it does.
func agyEvidenceProblems(open []HostRegistration, evidence []AgyHostEvidence) (problems []string) {
	seen := map[int64]bool{}
	for _, e := range evidence {
		switch {
		case seen[e.Registration]:
			problems = append(problems, fmt.Sprintf("registration %d of host %s was reported twice", e.Registration, e.Host))
		case !slices.ContainsFunc(open, func(r HostRegistration) bool { return r.ID == e.Registration }):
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
// the ledger is still at revision, the snapshot the inspection was made on; the cutover is still possible; and the evidence
// is exactly one verified entry for each open registration. It returns the reasons it was not verified, none when it was.
// The evidence is kept for the owner either way.
func (s *Store) RecordAgyEvidence(ctx context.Context, cutover string, revision int64, evidence []AgyHostEvidence, now time.Time) (problems []string, err error) {
	err = s.Write(ctx, func(tx *sql.Tx) error {
		problems = nil
		snapshot, err := hostRegistrations(ctx, tx)
		if err != nil {
			return err
		}
		if snapshot.Revision != revision {
			problems = append(problems, "hosts changed during the verification; run the activation again")
		}
		if err := agyCutoverPossible(ctx, tx); err != nil {
			problems = append(problems, err.Error())
		}
		problems = append(problems, agyEvidenceProblems(snapshot.Open(), evidence)...)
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

package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// AgyCutover is the one-time move of Antigravity out of boxes. From its start no box runs a legacy agy CLI again: legacy agy
// boxes take no turn and get no agy mounts, and the legacy account switch is refused. It is never undone. Verified says a
// read-only verification found no legacy agy CLI or sign-in copy on any host or volume, which the first activation of an
// Antigravity account needs.
type AgyCutover struct {
	ID       string
	Verified bool
}

// AgyHostEvidence is what the verification of one host found: verified, or not and why. Registration is the host's
// registration, from HostRegistrations, read before the host was inspected: evidence of a registration that is no longer
// the host's current one verifies nothing, since another machine may answer to its name now.
type AgyHostEvidence struct {
	Host         contract.HostName
	Registration int64
	Verified     bool
	Detail       string
}

// HostRegistrations is each registered host's current registration in the host ledger. A host removed and added again
// under the same name has a new one.
func (s *Store) HostRegistrations(ctx context.Context) (map[contract.HostName]int64, error) {
	return hostRegistrations(ctx, s.Read())
}

func hostRegistrations(ctx context.Context, q sqlQuery) (map[contract.HostName]int64, error) {
	type registration struct {
		host contract.HostName
		n    int64
	}
	rows, err := queryAll(ctx, q, func(rows scanner) (r registration, err error) {
		err = rows.Scan(&r.host, &r.n)
		return
	}, "SELECT h.name, max(l.registration) FROM hosts h JOIN host_ledger l ON l.host=h.name GROUP BY h.name")
	out := make(map[contract.HostName]int64, len(rows))
	for _, r := range rows {
		out[r.host] = r.n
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
	held, _, err := s.AgyCutover(ctx)
	if err != nil {
		s.agyStarts.RUnlock()
		return "", nil, err
	}
	return held.ID, s.agyStarts.RUnlock, nil
}

// BeginAgyCutover starts the cutover under a fresh id, or returns the one already started. Starting it governs Antigravity:
// its row in provider_activations holds every agy session's work until an account is activated, and the revision moves, so
// an admission read before the cutover is stale after it.
func (s *Store) BeginAgyCutover(ctx context.Context, now time.Time) (AgyCutover, error) {
	if !s.agyStarts.TryLock() {
		if current, begun, err := s.AgyCutover(ctx); begun || err != nil {
			return current, err
		}
		return AgyCutover{}, errors.New("a box is starting; retry Antigravity activation after it finishes")
	}
	defer s.agyStarts.Unlock()
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return AgyCutover{}, err
	}
	var cutover AgyCutover
	err := s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "INSERT INTO agy_cutover(one,id,state,started_at,verified_at) VALUES(1,?,'held',?,0) ON CONFLICT(one) DO NOTHING", "agycut_"+hex.EncodeToString(raw[:]), now.UnixMilli())
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 1 {
			if _, err := tx.ExecContext(ctx, "INSERT INTO provider_activations(provider,account,generation,state,target,attempt,live_account,live_generation,detail,updated_at) VALUES(?,'',0,?,'',0,'',0,?,?) ON CONFLICT(provider) DO NOTHING", contract.ProviderAgy, contract.ProviderHeld, "Antigravity moved out of boxes; it serves nothing until an account is activated", now.UnixMilli()); err != nil {
				return err
			}
			if _, err := bumpActivation(ctx, tx, false); err != nil {
				return err
			}
		}
		return tx.QueryRowContext(ctx, "SELECT id,state='verified' FROM agy_cutover WHERE one=1").Scan(&cutover.ID, &cutover.Verified)
	})
	return cutover, err
}

// AgyVerification is what one verification of the cutover recorded: each host's evidence, with every host the ledger holds
// that the verifier left out recorded unverified, and evidence of a registration no longer current recorded unverified too.
// PartialHistory says the store's host ledger does not reach back to its creation, so a host removed before the ledger
// began may have held a legacy agy program or sign-in that no verification of today's hosts can find: the cutover is then
// never verified, however clean every recorded host is.
type AgyVerification struct {
	Hosts          []AgyHostEvidence
	Verified       bool
	PartialHistory bool
}

// RecordAgyEvidence records one verification of the cutover, host by host, against every host name the ledger holds and
// each host's current registration, read in the same transaction, so no host registered or replaced meanwhile escapes it.
// It marks the cutover verified only when the ledger is complete, the evidence named at least one host, and every recorded
// host is verified on its current registration.
func (s *Store) RecordAgyEvidence(ctx context.Context, cutover string, evidence []AgyHostEvidence, now time.Time) (out AgyVerification, err error) {
	err = s.Write(ctx, func(tx *sql.Tx) error {
		out = AgyVerification{}
		var partial int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM meta WHERE key='host_ledger' AND value='partial'").Scan(&partial); err != nil {
			return err
		}
		out.PartialHistory = partial > 0
		ledger, err := listIDs[contract.HostName](ctx, tx, "SELECT DISTINCT host FROM host_ledger ORDER BY host")
		if err != nil {
			return err
		}
		current, err := hostRegistrations(ctx, tx)
		if err != nil {
			return err
		}
		for _, host := range evidence {
			if registration, ok := current[host.Host]; host.Verified && (!ok || host.Registration != registration) {
				host.Verified, host.Detail = false, "registered again since it was inspected"
			}
			out.Hosts = append(out.Hosts, host)
		}
		for _, host := range ledger {
			if !slices.ContainsFunc(evidence, func(e AgyHostEvidence) bool { return e.Host == host }) {
				out.Hosts = append(out.Hosts, AgyHostEvidence{Host: host, Detail: "registered, but the verification did not cover it"})
			}
		}
		out.Verified = !out.PartialHistory && len(out.Hosts) > 0
		for _, host := range out.Hosts {
			if _, err := tx.ExecContext(ctx, "INSERT INTO agy_cutover_hosts(cutover,host,verified,detail,at) VALUES(?,?,?,?,?) ON CONFLICT(cutover,host) DO UPDATE SET verified=excluded.verified,detail=excluded.detail,at=excluded.at", cutover, host.Host, host.Verified, host.Detail, now.UnixMilli()); err != nil {
				return err
			}
			out.Verified = out.Verified && host.Verified
		}
		if !out.Verified {
			return nil
		}
		result, err := tx.ExecContext(ctx, "UPDATE agy_cutover SET state='verified',verified_at=? WHERE one=1 AND id=?", now.UnixMilli(), cutover)
		return noRows(result, err, ErrNotFound)
	})
	return out, err
}

// AgyVerifiedHosts are the hosts the cutover's verification verified.
func (s *Store) AgyVerifiedHosts(ctx context.Context, cutover string) ([]contract.HostName, error) {
	return queryAll(ctx, s.read, func(rows scanner) (host contract.HostName, err error) {
		err = rows.Scan(&host)
		return
	}, "SELECT host FROM agy_cutover_hosts WHERE cutover=? AND verified=1 ORDER BY host", cutover)
}

// LegacyAgyBoxes counts the boxes that may still run a legacy agy CLI: an agy harness or agy mounts, and not stopped.
func (s *Store) LegacyAgyBoxes(ctx context.Context) (n int, err error) {
	err = s.read.QueryRowContext(ctx, "SELECT COUNT(*) FROM boxes WHERE (harness=? OR agy=1) AND state NOT IN (?,?,?)", contract.HarnessAgy, contract.BoxStopped, contract.BoxDeleted, contract.BoxFailed).Scan(&n)
	return n, err
}

package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"github.com/resident-labs/dyna/box"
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

// AgyHostEvidence is what the verification of one host found: verified, or not and why.
type AgyHostEvidence struct {
	Host     contract.HostName
	Verified bool
	Detail   string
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
			if _, err := tx.ExecContext(ctx, "INSERT INTO provider_activations(provider,account,generation,state,target,attempt,detail,updated_at) VALUES(?,'',0,?,'',0,?,?) ON CONFLICT(provider) DO NOTHING", contract.ProviderAgy, contract.ProviderHeld, "Antigravity moved out of boxes; it serves nothing until an account is activated", now.UnixMilli()); err != nil {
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

// RecordAgyEvidence records one verification of the cutover, host by host, with every host registered now that the
// verification left out recorded unverified, read in the same transaction so no host registered meanwhile escapes it. It
// marks the cutover verified when the evidence named at least one host and every recorded host is verified, and returns
// what it recorded.
func (s *Store) RecordAgyEvidence(ctx context.Context, cutover string, evidence []AgyHostEvidence, now time.Time) (recorded []AgyHostEvidence, verified bool, err error) {
	err = s.Write(ctx, func(tx *sql.Tx) error {
		recorded = slices.Clone(evidence)
		registered, err := listIDs[contract.HostName](ctx, tx, "SELECT name FROM hosts WHERE state!=? ORDER BY name", box.HostRemoved)
		if err != nil {
			return err
		}
		for _, host := range registered {
			if !slices.ContainsFunc(evidence, func(e AgyHostEvidence) bool { return e.Host == host }) {
				recorded = append(recorded, AgyHostEvidence{Host: host, Detail: "registered, but the verification did not cover it"})
			}
		}
		verified = len(recorded) > 0
		for _, host := range recorded {
			if _, err := tx.ExecContext(ctx, "INSERT INTO agy_cutover_hosts(cutover,host,verified,detail,at) VALUES(?,?,?,?,?) ON CONFLICT(cutover,host) DO UPDATE SET verified=excluded.verified,detail=excluded.detail,at=excluded.at", cutover, host.Host, host.Verified, host.Detail, now.UnixMilli()); err != nil {
				return err
			}
			verified = verified && host.Verified
		}
		if !verified {
			return nil
		}
		result, err := tx.ExecContext(ctx, "UPDATE agy_cutover SET state='verified',verified_at=? WHERE one=1 AND id=?", now.UnixMilli(), cutover)
		return noRows(result, err, ErrNotFound)
	})
	return recorded, verified, err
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

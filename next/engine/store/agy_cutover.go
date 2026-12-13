package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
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

// BeginAgyCutover starts the cutover under a fresh id, or returns the one already started.
func (s *Store) BeginAgyCutover(ctx context.Context, now time.Time) (AgyCutover, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return AgyCutover{}, err
	}
	var cutover AgyCutover
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO agy_cutover(one,id,state,started_at,verified_at) VALUES(1,?,'held',?,0) ON CONFLICT(one) DO NOTHING", "agycut_"+hex.EncodeToString(raw[:]), now.UnixMilli()); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, "SELECT id,state='verified' FROM agy_cutover WHERE one=1").Scan(&cutover.ID, &cutover.Verified)
	})
	return cutover, err
}

// RecordAgyEvidence records one verification of the cutover, host by host, and marks the cutover verified when it named at
// least one host and verified every one.
func (s *Store) RecordAgyEvidence(ctx context.Context, cutover string, evidence []AgyHostEvidence, now time.Time) (verified bool, err error) {
	err = s.Write(ctx, func(tx *sql.Tx) error {
		verified = len(evidence) > 0
		for _, host := range evidence {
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
	return verified, err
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

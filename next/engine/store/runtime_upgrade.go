package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// Increment only for releases that cannot serve existing provider workers.
// The first versioned engine must also recognize unversioned (major 0) pins.
const RuntimeMajor = 1

// RuntimeTicket identifies one bounded maintenance window, not a provider
// credential. Never expose signed-in account IDs or message bodies in it.
type RuntimeTicket struct {
	Store, Epoch, Rooms, Artifact, ID string
	From, To                          int
	Revision, Deadline                int64
}

type RuntimePreview struct {
	Ticket                                    RuntimeTicket
	Providers, Conversations, Agents, Pending int
	Paused                                    []contract.RoomID
	TerminalCandidates                        []contract.SessionID
	Rooms                                     int
	Busy, blocked                             []string
	stopped                                   int64
	activations                               []ProviderActivation
}

// Read the old schema without Store.Open: neither preview nor offline
// preparation may migrate it, even when the operator is running a new build.
func PreviewRuntimeUpgrade(ctx context.Context, data string, major int) (RuntimePreview, error) {
	db, err := sql.Open("sqlite", "file:"+url.PathEscape((box.Layout{Data: data}).Store())+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return RuntimePreview{}, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RuntimePreview{}, err
	}
	defer tx.Rollback()
	return runtimePreview(ctx, tx, major)
}

func runtimePreview(ctx context.Context, q sqlQuery, major int) (RuntimePreview, error) {
	p := RuntimePreview{Ticket: RuntimeTicket{To: major}}
	version, err := supportedSchema(ctx, q, floorVersion, floorCommit)
	if err != nil {
		return p, err
	}
	if version < 161 {
		return p, needBootstrapSchema(version)
	}
	var epoch string
	if err := q.QueryRowContext(ctx, `SELECT (SELECT value FROM meta WHERE key='store_id'), (SELECT value FROM meta WHERE key='engine_state'),coalesce((SELECT value FROM meta WHERE key='runtime_major'),'0')`).Scan(&p.Ticket.Store, &epoch, &p.Ticket.From); err != nil {
		return p, err
	}
	var state engineState
	if err := json.Unmarshal([]byte(epoch), &state); err != nil {
		return p, err
	}
	p.Ticket.Epoch = fmt.Sprintf("%s:%d", state.Build, state.StartedAt)
	if state.StoppedAt != nil {
		p.stopped = *state.StoppedAt
	}
	p.Ticket.Revision, err = activationRevision(ctx, q)
	if err != nil {
		return p, err
	}
	p.activations, err = queryAll(ctx, q, scanActivation, "SELECT "+activationColumns+" FROM provider_activations ORDER BY provider")
	if err != nil {
		return p, err
	}
	p.Providers = len(p.activations)
	for _, a := range p.activations {
		if !a.Serving() || a.Generation <= 0 {
			p.blocked = append(p.blocked, fmt.Sprintf("%s is not stably serving", a.Provider))
		}
	}
	rooms, err := q.QueryContext(ctx, `WITH changed AS (
 SELECT room,max(seq) AS seq FROM events INDEXED BY events_type_seq
 WHERE type IN ('room.paused','room.resumed') GROUP BY room)
 SELECT id,coalesce(paused_at,0),state,coalesce(seq,0) FROM rooms
 LEFT JOIN changed ON room=id ORDER BY id`)
	if err != nil {
		return p, err
	}
	defer rooms.Close()
	hash := sha256.New()
	for rooms.Next() {
		var id contract.RoomID
		var paused, seq int64
		var status string
		if err := rooms.Scan(&id, &paused, &status, &seq); err != nil {
			return p, err
		}
		p.Rooms++
		if paused != 0 {
			p.Paused = append(p.Paused, id)
		}
		if status != "open" {
			p.Busy = append(p.Busy, fmt.Sprintf("room %s is %s", id, status))
		}
		fmt.Fprintf(hash, "%q:%d:%d\n", id, paused, seq)
	}
	if err := rooms.Err(); err != nil {
		return p, err
	}
	// Bootstrap deliberately pauses every room after its preflight. Later
	// majors keep the same pause set through the fence, swap and smoke.
	if p.Ticket.From != 0 {
		if err := p.CheckSmokeRoom(); err != nil {
			p.blocked = append(p.blocked, err.Error())
		}
	}
	p.Ticket.Rooms = fmt.Sprintf("%x", hash.Sum(nil))
	if err := q.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM session_conversations c JOIN sessions s ON s.id=c.session WHERE s.state='open' AND c.generation<>''),(SELECT count(*) FROM agent_conversations WHERE name LIKE 'wf-%'),(SELECT count(*) FROM deliveries INDEXED BY deliveries_open WHERE to_kind='session' AND state IN ('pending','taken') AND state='pending' AND wake=1)`).Scan(&p.Conversations, &p.Agents, &p.Pending); err != nil {
		return p, err
	}
	for _, check := range []struct{ label, query string }{
		{"open turns", `SELECT count(*) FROM turns WHERE ended_at IS NULL`},
		{"running agents", `SELECT count(*) FROM agents WHERE state='running'`},
		{"active workflows", `SELECT count(*) FROM wf_runs wr WHERE state='running' OR ` + workflow2Holds},
		{"waiting admissions", `SELECT count(*) FROM runtime_admissions`},
		{"unsettled tools", `SELECT count(*) FROM runtime_tool_claims`},
		{"unsettled handoffs", `SELECT count(*) FROM session_handoffs WHERE carrier='' AND ((summary IS NULL AND expires>unixepoch('subsec')*1000) OR summary<>'')`},
	} {
		var count int
		if err := q.QueryRowContext(ctx, check.query).Scan(&count); err != nil {
			return p, err
		}
		if count != 0 {
			p.Busy = append(p.Busy, fmt.Sprintf("%d %s", count, check.label))
		}
	}
	if p.Ticket.From == 0 {
		var n int
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM wf_runs WHERE state='idle'`).Scan(&n); err != nil {
			return p, err
		}
		if n > 0 {
			p.blocked = append(p.blocked, fmt.Sprintf("%d idle workflows on unversioned engine", n))
		}
	}
	p.TerminalCandidates, err = listIDs[contract.SessionID](ctx, q, `SELECT session FROM boxes b JOIN sessions s ON s.id=b.session WHERE s.state='open' AND b.state='ready'`)
	if err != nil {
		return p, err
	}
	ids, err := listIDs[contract.SessionID](ctx, q, `SELECT id FROM sessions WHERE state='open' AND shell_jobs>0`)
	if err != nil {
		return p, err
	}
	held, err := (&Store{}).responsibilities(ctx, q, ids, nil)
	if err != nil {
		return p, err
	}
	for _, id := range ids {
		if n := held[id].Count(contract.ResponsibilityShellJob); n > 0 {
			p.blocked = append(p.blocked, fmt.Sprintf("%s has %d local jobs", id, n))
		}
	}
	return p, nil
}

func needBootstrapSchema(version int) error {
	return fmt.Errorf("runtime upgrade from schema %d requires the last unversioned engine at schema 161 first", version)
}

// Step 145 introduced provider pins. From schema 146 onward, a missing
// activation table is an error, never evidence of an unprovisioned store.
func runtimePins(ctx context.Context, q sqlQuery, version int) (int, error) {
	if version < 146 {
		return 0, nil
	}
	var count int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM provider_activations`).Scan(&count); err != nil {
		return 0, err
	}
	if count != 0 && version < 161 {
		return 0, needBootstrapSchema(version)
	}
	return count, nil
}

// CheckRuntimeMajor guards ordinary deploys. Busy work and unchanged pins are
// normal in that case. It does not inspect conversations or require a fence.
func CheckRuntimeMajor(ctx context.Context, l box.Layout, major int) error {
	db, err := sql.Open("sqlite", "file:"+url.PathEscape(l.Store())+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	version, err := supportedSchema(ctx, tx, floorVersion, floorCommit)
	if err != nil {
		return err
	}
	count, err := runtimePins(ctx, tx, version)
	if err != nil {
		return err
	}
	var installed int
	if err := tx.QueryRowContext(ctx, `SELECT coalesce((SELECT value FROM meta WHERE key='runtime_major'),'0')`).Scan(&installed); err != nil {
		return err
	}
	if installed > major {
		return errors.New("cannot downgrade a runtime major")
	}
	if installed != major && count != 0 {
		return errors.New("provider pins require an explicit --runtime-upgrade")
	}
	return nil
}

// BootstrapFingerprint binds the operator's exact pre-paused set, including
// every pause/resume change, to this engine process and activation snapshot.
func (t RuntimeTicket) BootstrapFingerprint() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s\n%s\n%d\n%s\n", t.Store, t.Epoch, t.Revision, t.Rooms))))
}

func (p RuntimePreview) Probe(ctx context.Context, probe func(context.Context, private.Activation) error) error {
	for _, row := range p.activations {
		if err := probe(ctx, row.Activation); err != nil {
			return fmt.Errorf("cannot verify %s generation %d: %w", row.Provider, row.Generation, err)
		}
	}
	return nil
}

func (p RuntimePreview) CheckSmokeRoom() error {
	if p.Rooms == len(p.Paused) {
		return errors.New("box lifecycle smoke requires an unpaused room; retry when a room is available")
	}
	return nil
}

func (p RuntimePreview) Check() error {
	if p.Ticket.To <= p.Ticket.From || p.Providers == 0 {
		return errors.New("no forward runtime upgrade required")
	}
	if p.stopped != 0 {
		return errors.New("preview requires a running engine")
	}
	if len(p.blocked) > 0 {
		return fmt.Errorf("runtime upgrade blocked: %v", p.blocked)
	}
	return nil
}

func (p RuntimePreview) Ready() error {
	if len(p.Busy) > 0 || len(p.blocked) > 0 {
		return fmt.Errorf("runtime upgrade deferred: %v", slices.Concat(p.blocked, p.Busy))
	}
	if p.Ticket.To <= p.Ticket.From || p.Providers == 0 {
		return errors.New("no forward runtime upgrade required")
	}
	if p.Ticket.From == 0 && p.Rooms != len(p.Paused) {
		return errors.New("bootstrap requires the operator to pause all rooms and suspend room administration before shutdown")
	}
	return nil
}
func (p RuntimePreview) BootstrapTicket(artifact string) (RuntimeTicket, error) {
	if p.Ticket.From != 0 || p.stopped != 0 {
		return RuntimeTicket{}, errors.New("bootstrap requires the running unversioned engine")
	}
	return p.ticket(artifact)
}
func (p RuntimePreview) ticket(artifact string) (RuntimeTicket, error) {
	if err := p.Ready(); err != nil {
		return RuntimeTicket{}, err
	}
	t := p.Ticket
	t.ID, t.Artifact, t.Deadline = rand.Text(), artifact, time.Now().Add(90*time.Second).UnixMilli()
	return t, nil
}

// A ticket on a versioned engine is acquired inside the same writer as
// dispatch and workflow starts. It never changes the operator's room pauses.
func (s *Store) FenceRuntimeUpgrade(ctx context.Context, major int, artifact string) (RuntimeTicket, error) {
	return s.FenceRuntimePreview(ctx, RuntimeTicket{To: major, Artifact: artifact})
}
func (s *Store) FenceRuntimePreview(ctx context.Context, expected RuntimeTicket) (t RuntimeTicket, err error) {
	var candidates []contract.SessionID
	err = s.Write(ctx, func(tx *sql.Tx) error {
		if s.runtimeFenced() {
			return errors.New("another runtime upgrade has admission closed")
		}
		p, err := runtimePreview(ctx, tx, expected.To)
		if err != nil {
			return err
		}
		if p.Ticket.From == 0 || p.stopped != 0 {
			return errors.New("expected a live, versioned engine")
		}
		if expected.Store != "" {
			want := p.Ticket
			want.Artifact = expected.Artifact
			if want != expected {
				return ErrAdmissionStale
			}
		}
		t, err = p.ticket(expected.Artifact)
		if err != nil {
			return err
		}
		data, err := json.Marshal(t)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key,value) VALUES('runtime_fence',?)`, string(data)); err != nil {
			return err
		}
		s.runtimeFence = t
		candidates = p.TerminalCandidates
		return nil
	})
	if err != nil && t.ID != "" {
		// A lost owner connection can cancel Commit after the writer closed
		// admission. Do not strand pending deliveries without an expiry wake.
		return RuntimeTicket{}, errors.Join(err, s.ReleaseRuntimeFence(context.Background(), t.ID))
	}
	if err == nil {
		time.AfterFunc(time.Until(time.UnixMilli(t.Deadline)), func() { _ = s.ReleaseRuntimeFence(context.Background(), t.ID) })
		// WakeTerminal is now fenced. Read the in-memory holds outside the
		// writer, where it is safe to take the live session locks.
		if len(s.openTerminals(candidates)) != 0 {
			return RuntimeTicket{}, errors.Join(errors.New("close open box terminals before upgrading"), s.ReleaseRuntimeFence(context.Background(), t.ID))
		}
	}
	return t, err
}

// Only called by the store writer. Expiry is checked synchronously even if
// the timer's wake is queued behind the next dispatch.
func (s *Store) runtimeFenced() bool { return s.runtimeFence.Deadline > time.Now().UnixMilli() }
func (s *Store) ReleaseRuntimeFence(ctx context.Context, id string) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		if id == "" || s.runtimeFence.ID != id {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key='runtime_fence'`); err != nil {
			return err
		}
		s.runtimeFence = RuntimeTicket{}
		return s.wakeWaitingSessions(ctx, tx)
	})
}

// RuntimeCompactor reads only the old engine's acknowledged, visible state.
type RuntimeCompactor func(context.Context, *Store, box.Layout, contract.SessionID, string, Conversation, string) (string, error)

type runtimeCheckpoint struct {
	Session                    contract.SessionID
	Agent, Generation, Summary string
	Profile                    contract.ProfileName
	Provider                   contract.AccountProvider
}

type runtimeUpgrade struct {
	Ticket      RuntimeTicket
	Sources     []private.Activation
	Checkpoints []runtimeCheckpoint
	Started     bool
}

func (p RuntimePreview) verifyStopped(t RuntimeTicket) error {
	if err := p.Ready(); err != nil {
		return err
	}
	expected := p.Ticket
	expected.ID, expected.Artifact, expected.Deadline = t.ID, t.Artifact, t.Deadline
	if t != expected || t.Artifact == "" || t.ID == "" || p.stopped == 0 || p.stopped >= t.Deadline {
		return errors.New("runtime upgrade needs the exact fenced engine, cleanly stopped before expiry")
	}
	return nil
}

// PrepareRuntimeUpgrade runs after the old engine exits, but before replacing
// any executable. Only meta changes. Old binaries can still open this store.
func PrepareRuntimeUpgrade(ctx context.Context, l box.Layout, t RuntimeTicket, compact RuntimeCompactor) error {
	lock, err := lockStore(l)
	if err != nil {
		return err
	}
	defer lock.Close()
	db, err := sql.Open("sqlite", "file:"+url.PathEscape(l.Store())+"?mode=rw&_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)")
	if err != nil {
		return err
	}
	defer db.Close()
	p, err := runtimePreview(ctx, db, t.To)
	if err != nil {
		return err
	}
	if err := p.verifyStopped(t); err != nil {
		return err
	}
	if t.From != 0 {
		var raw []byte
		var issued RuntimeTicket
		if err := db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='runtime_fence'`).Scan(&raw); err != nil {
			return err
		}
		if json.Unmarshal(raw, &issued) != nil || issued != t {
			return errors.New("runtime fence was released or replaced")
		}
	}
	var started bool
	if err := db.QueryRowContext(ctx, `SELECT coalesce((SELECT json_extract(value,'$.Started') FROM meta WHERE key='runtime_upgrade'),0)`).Scan(&started); err != nil {
		return err
	}
	if started {
		return errors.New("a committed upgrade is already in progress")
	}
	plan := runtimeUpgrade{Ticket: t}
	for _, row := range p.activations {
		plan.Sources = append(plan.Sources, row.Activation)
	}
	sources, err := queryAll(ctx, db, func(r scanner) (c runtimeCheckpoint, err error) {
		err = r.Scan(&c.Session, &c.Agent, &c.Profile)
		return
	}, `SELECT c.session,'',s.profile FROM session_conversations c JOIN sessions s ON s.id=c.session
 JOIN turns t ON t.id=c.turn WHERE s.state='open' AND c.generation<>''
 AND NOT EXISTS(SELECT 1 FROM events e INDEXED BY events_type_seq WHERE e.type='session.profile_changed'
 AND e.seq>t.started_seq AND json_extract(CAST(e.body AS TEXT),'$.session')=s.id)
 UNION ALL SELECT c.session,c.name,'' FROM agent_conversations c JOIN sessions s ON s.id=c.session
 WHERE c.name LIKE 'wf-%' AND c.provider<>'' AND s.state='open'`)
	if err != nil {
		return err
	}
	st := &Store{read: db}
	for _, cp := range sources {
		var c Conversation
		if cp.Agent == "" {
			c, err = sessionConversation(ctx, db, cp.Session)
		} else {
			c, err = agentConversation(ctx, db, cp.Session, cp.Agent)
			cp.Profile = c.AgentProfile
		}
		if err != nil {
			return err
		}
		var last string
		var pending int64
		if t.From > 0 {
			err = db.QueryRowContext(ctx, `SELECT summary,target FROM runtime_checkpoints WHERE session=? AND agent=? AND generation=? AND profile=?`, cp.Session, cp.Agent, c.Generation, cp.Profile).Scan(&last, &pending)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		origin := c.Activation
		if pending != 0 {
			origin.Generation = pending
		}
		// An unrelated account switch owns its own conversation transition.
		if !slices.Contains(plan.Sources, origin) {
			continue
		}
		if cp.Profile == "" {
			return fmt.Errorf("missing source profile for %s %s", cp.Session, cp.Agent)
		}
		cp.Provider, cp.Generation = origin.Provider, c.Generation
		cp.Summary, err = compact(ctx, st, l, cp.Session, cp.Agent, c, last)
		if err != nil {
			return fmt.Errorf("compact session %s: %w", cp.Session, err)
		}
		if len(cp.Summary) > 16<<10 {
			return fmt.Errorf("session %s checkpoint exceeds 16 KiB", cp.Session)
		}
		plan.Checkpoints = append(plan.Checkpoints, cp)
	}
	data, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key,value) VALUES('runtime_upgrade',?)`, string(data))
	return err
}

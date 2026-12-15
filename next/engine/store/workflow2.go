package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// Workflows v2: a run's script runs in its owner session's box; the engine keeps the run, its nodes (agent() and exec() calls,
// with agent results as the cache a restarted script reads) and the inboxes of persistent runs, named per room.

// Workflow2Run is one run. Script is the newest version. Usage holds what nodes no longer counted used: restarted attempts and the
// nodes of items the graph no longer keeps.
type Workflow2Run struct {
	ID          contract.WorkflowRunID
	Room        contract.RoomID
	Session     contract.SessionID
	Name        string
	Description string
	Script      string
	Version     int
	Args        string
	Profiles    []contract.ProfileName
	Inbox       bool
	State       contract.Workflow2State
	Status      string
	StatusAt    time.Time
	Result      string
	Usage       contract.Usage
	ClientID    string
	Started     time.Time
	Ended       time.Time
}

// Workflow2NameTaken refuses a second live run of an inbox name in a room.
type Workflow2NameTaken struct {
	Run contract.WorkflowRunID
}

func (e *Workflow2NameTaken) Error() string { return "inbox name taken by " + string(e.Run) }

// ErrWorkflow2InboxChange refuses a new script for a live run that adds or drops meta.inbox.
var ErrWorkflow2InboxChange = errors.New("a live run keeps meta.inbox")

// ErrWorkflow2Ended says the run has ended, or the item or node is no longer the run's to change.
var ErrWorkflow2Ended = errors.New("workflow run has ended")

// Workflow2InboxLimit is the most items an inbox keeps waiting; a new one past it drops the oldest.
const Workflow2InboxLimit = 1000

// workflow2KeptItems is how many ended items of a run keep their nodes in the graph.
const workflow2KeptItems = 200

// workflow2Busy says the run wr has work in hand: a node queued or running, or an item waiting in its inbox or taken by it.
const workflow2Busy = `(EXISTS (SELECT 1 FROM wf_nodes n WHERE n.run=wr.id AND n.state IN ('queued','running')) OR wr.inbox=1 AND EXISTS (SELECT 1 FROM wf_inbox i WHERE i.room=wr.room AND i.name=wr.name AND (i.state='waiting' OR i.state='taken' AND i.run=wr.id)))`

// workflow2Holds says the live run wr needs its owner's box: a one-shot run always does, since its script is running; a persistent
// run while it has work in hand. An idle persistent run holds nothing, and a new item wakes the box.
const workflow2Holds = `wr.state IN ('running','idle') AND (wr.inbox=0 OR ` + workflow2Busy + `)`

const workflow2RunColumns = "id,room,session,name,description,script,version,args,profiles,inbox,state,status,status_at,result,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens,client_id,started_at,ended_at"

func scanWorkflow2Run(row scanner) (Workflow2Run, error) {
	var run Workflow2Run
	var profiles string
	var statusAt, started, ended int64
	err := row.Scan(&run.ID, &run.Room, &run.Session, &run.Name, &run.Description, &run.Script, &run.Version, &run.Args, &profiles, &run.Inbox, &run.State, &run.Status, &statusAt, &run.Result, &run.Usage.Model, &run.Usage.InputTokens, &run.Usage.OutputTokens, &run.Usage.CacheReadTokens, &run.Usage.CacheWriteTokens, &run.ClientID, &started, &ended)
	if err != nil {
		return run, err
	}
	run.StatusAt, run.Started, run.Ended = fromMillis(statusAt), time.UnixMilli(started).UTC(), fromMillis(ended)
	return run, json.Unmarshal([]byte(profiles), &run.Profiles)
}

// Workflow2Placement is the layout the owner and all declared roles share,
// resolved under the profile registry lock. A nil proof permits only a retry
// that makes no change, even if admission has since become unavailable.
type Workflow2Placement struct {
	Parent      contract.ProfileName
	ComputeOnly bool
	Revision    int64
}

var ErrWorkflow2Placement = errors.New("the workflow and its owner's box need different layouts; wait for box migration or choose profiles on the same side of the migration")

// A workflow can start a queued command in the box without another engine check.
var ErrTaskWorkflow = errors.New("workflows cannot run in a bounded task; start dedicated child sessions instead so they share the task deadline")

func (s *Store) checkWorkflow2Placement(ctx context.Context, tx *sql.Tx, owner contract.SessionID, placement *Workflow2Placement) error {
	if placement == nil {
		return ErrWorkflow2Placement
	}
	if err := s.CheckAdmission(ctx, tx, Admission{Revision: placement.Revision}); err != nil {
		return err
	}
	var parent contract.ProfileName
	var computeOnly, tasked bool
	err := tx.QueryRowContext(ctx, `SELECT s.profile,coalesce(w.conversations,0) AND b.harness='' AND w.generation<>'',
 EXISTS(SELECT 1 FROM task_sessions WHERE session=s.id)
 FROM sessions s LEFT JOIN boxes b ON b.session=s.id AND b.state!='deleted'
 LEFT JOIN box_workspaces w ON w.box=b.id WHERE s.id=? AND s.state='open' AND s.closed_at IS NULL`, owner).Scan(&parent, &computeOnly, &tasked)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSessionClosing
	}
	if err != nil {
		return err
	}
	if tasked {
		return ErrTaskWorkflow
	}
	if placement.Parent != parent {
		return ErrAdmissionStale
	}
	if placement.ComputeOnly != computeOnly {
		return ErrWorkflow2Placement
	}
	return nil
}

// InsertWorkflow2Run records a new run. A repeated client ID of the same owner returns the first run instead.
// The bool reports whether this call inserted the run.
func (s *Store) InsertWorkflow2Run(ctx context.Context, run Workflow2Run, placement *Workflow2Placement) (Workflow2Run, bool, error) {
	profiles, err := json.Marshal(run.Profiles)
	if err != nil {
		return run, false, err
	}
	changed := false
	err = s.Write(ctx, func(tx *sql.Tx) error {
		if s.runtimeFenced() {
			return ErrRefreshBusy
		}
		if run.ClientID != "" {
			first, err := scanWorkflow2Run(tx.QueryRowContext(ctx, "SELECT "+workflow2RunColumns+" FROM wf_runs WHERE session=? AND client_id=?", run.Session, run.ClientID))
			if err == nil {
				run = first
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if err := s.checkWorkflow2Placement(ctx, tx, run.Session, placement); err != nil {
			return err
		}
		if err := workflow2NameFree(ctx, tx, run.Room, run.Name, run.Inbox, run.ID); err != nil {
			return err
		}
		run.State, run.Version = contract.Workflow2Running, 1
		if _, err := tx.ExecContext(ctx, "INSERT INTO wf_runs(id,room,session,name,description,script,version,args,profiles,inbox,state,client_id,started_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)", run.ID, run.Room, run.Session, run.Name, run.Description, run.Script, run.Version, run.Args, string(profiles), run.Inbox, run.State, run.ClientID, run.Started.UnixMilli()); err != nil {
			return err
		}
		changed = true
		return workflow2StateOf(ctx, tx, &run)
	})
	return run, changed && err == nil, err
}

// workflow2NameFree refuses an inbox name a live run of the room other than self holds.
func workflow2NameFree(ctx context.Context, tx *sql.Tx, room contract.RoomID, name string, inbox bool, self contract.WorkflowRunID) error {
	if !inbox {
		return nil
	}
	var holder contract.WorkflowRunID
	err := tx.QueryRowContext(ctx, "SELECT id FROM wf_runs WHERE room=? AND name=? AND inbox=1 AND state IN ('running','idle') AND id!=?", room, name, self).Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return &Workflow2NameTaken{Run: holder}
}

// Workflow2Edit is the snapshot the owner agreed to edit. Session continues need no snapshot.
type Workflow2Edit struct {
	Version int
	Restart bool
}

var ErrWorkflow2Stale = errors.New("the script version has changed; reload it before applying an edit")
var ErrWorkflow2Changed = errors.New("the run is no longer in the expected state; check whether to edit or restart it")
var ErrWorkflow2Paused = errors.New("resume the room before editing its workflow")

// ContinueWorkflow2Run gives a run its next script version. A live run keeps going; an ended one opens again, keeping its nodes
// and inbox. The bool reports whether this call wrote a new version.
func (s *Store) ContinueWorkflow2Run(ctx context.Context, id contract.WorkflowRunID, script, description string, profiles []contract.ProfileName, inbox bool, edit *Workflow2Edit, placement *Workflow2Placement) (Workflow2Run, bool, error) {
	encoded, err := json.Marshal(profiles)
	if err != nil {
		return Workflow2Run{}, false, err
	}
	var run Workflow2Run
	changed := false
	err = s.Write(ctx, func(tx *sql.Tx) error {
		if s.runtimeFenced() {
			return ErrRefreshBusy
		}
		var err error
		if run, err = scanWorkflow2Run(tx.QueryRowContext(ctx, "SELECT "+workflow2RunColumns+" FROM wf_runs WHERE id=?", id)); err != nil {
			return err
		}
		if edit != nil {
			// Ending changes state without advancing the version. Check both under the same write as the restart.
			if run.Version != edit.Version {
				return ErrWorkflow2Stale
			}
			if restart := !run.State.Live(); restart != edit.Restart {
				return ErrWorkflow2Changed
			}
			var open, paused, deleting bool
			if err := tx.QueryRowContext(ctx, `SELECT s.state='open' AND s.closed_at IS NULL,r.paused_at IS NOT NULL,r.state!='open'
				FROM sessions s JOIN rooms r ON r.id=s.room WHERE s.id=?`, run.Session).Scan(&open, &paused, &deleting); err != nil {
				return err
			}
			if !open {
				return ErrSessionClosing
			}
			if deleting {
				return ErrRoomDeleting
			}
			if paused {
				return ErrWorkflow2Paused
			}
		}
		if run.State.Live() && inbox != run.Inbox {
			return ErrWorkflow2InboxChange
		}
		// A retried continue of a live run gives it the same script again, which is no new version.
		if run.State.Live() && script == run.Script {
			return nil
		}
		if err := s.checkWorkflow2Placement(ctx, tx, run.Session, placement); err != nil {
			return err
		}
		if err := workflow2NameFree(ctx, tx, run.Room, run.Name, inbox, run.ID); err != nil {
			return err
		}
		if !run.State.Live() {
			run.State, run.Result, run.Ended = contract.Workflow2Running, "", time.Time{}
		}
		run.Script, run.Description, run.Profiles, run.Inbox = script, description, profiles, inbox
		run.Version++
		if _, err = tx.ExecContext(ctx, "UPDATE wf_runs SET script=?,description=?,profiles=?,inbox=?,version=?,state=?,result=?,ended_at=0 WHERE id=?", script, description, string(encoded), inbox, run.Version, run.State, run.Result, run.ID); err != nil {
			return err
		}
		changed = true
		return workflow2StateOf(ctx, tx, &run)
	})
	return run, changed && err == nil, err
}

func (s *Store) Workflow2Run(ctx context.Context, id contract.WorkflowRunID) (Workflow2Run, error) {
	return scanWorkflow2Run(s.Read().QueryRowContext(ctx, "SELECT "+workflow2RunColumns+" FROM wf_runs WHERE id=?", id))
}

// LiveInboxRun finds the live run that holds an inbox name in a room.
func (s *Store) LiveInboxRun(ctx context.Context, room contract.RoomID, name string) (Workflow2Run, error) {
	return scanWorkflow2Run(s.Read().QueryRowContext(ctx, "SELECT "+workflow2RunColumns+" FROM wf_runs WHERE room=? AND name=? AND inbox=1 AND state IN ('running','idle')", room, name))
}

// LiveWorkflow2Runs lists the session's runs that have not ended, oldest first: the scripts its box runs.
func (s *Store) LiveWorkflow2Runs(ctx context.Context, session contract.SessionID) ([]Workflow2Run, error) {
	return queryAll(ctx, s.Read(), scanWorkflow2Run, "SELECT "+workflow2RunColumns+" FROM wf_runs WHERE session=? AND state IN ('running','idle') ORDER BY started_at,id", session)
}

// WorkflowsOnProfile lists the owners of live runs that use the profile, for placement checks and wakeups.
func (s *Store) WorkflowsOnProfile(ctx context.Context, name contract.ProfileName) ([]contract.SessionID, error) {
	return listIDs[contract.SessionID](ctx, s.Read(), `SELECT DISTINCT session FROM wf_runs
		WHERE state IN ('running','idle') AND EXISTS (SELECT 1 FROM json_each(profiles) WHERE value=?)`, name)
}

// LiveWorkflow2Profiles lists the profiles of the session's live runs, for its model route.
func (s *Store) LiveWorkflow2Profiles(ctx context.Context, session contract.SessionID) ([]contract.ProfileName, error) {
	return listIDs[contract.ProfileName](ctx, s.Read(), "SELECT DISTINCT p.value FROM wf_runs r, json_each(r.profiles) p WHERE r.session=? AND r.state IN ('running','idle')", session)
}

// workflow2SummaryColumns adds the node counts and the inbox's work in hand to a run's columns.
const workflow2SummaryColumns = workflow2RunColumns + `,
	(SELECT COUNT(*) FROM wf_nodes n WHERE n.run=wr.id AND n.state='queued'),
	(SELECT COUNT(*) FROM wf_nodes n WHERE n.run=wr.id AND n.state='running'),
	(SELECT COUNT(*) FROM wf_nodes n WHERE n.run=wr.id AND n.state='done'),
	(SELECT COUNT(*) FROM wf_nodes n WHERE n.run=wr.id AND n.state IN ('failed','stopped')),
	CASE WHEN wr.inbox=1 THEN (SELECT COUNT(*) FROM wf_inbox i WHERE i.room=wr.room AND i.name=wr.name AND (i.state='waiting' OR i.state='taken' AND i.run=wr.id)) ELSE 0 END,
	(SELECT COALESCE(SUM(n.input_tokens),0) FROM wf_nodes n WHERE n.run=wr.id),
	(SELECT COALESCE(SUM(n.output_tokens),0) FROM wf_nodes n WHERE n.run=wr.id),
	(SELECT COALESCE(SUM(n.cache_read_tokens),0) FROM wf_nodes n WHERE n.run=wr.id),
	(SELECT COALESCE(SUM(n.cache_write_tokens),0) FROM wf_nodes n WHERE n.run=wr.id)`

func scanWorkflow2Summary(row scanner) (contract.Workflow2Run, error) {
	var run Workflow2Run
	var profiles string
	var statusAt, started, ended int64
	var summary contract.Workflow2Run
	var nodes contract.Usage
	err := row.Scan(&run.ID, &run.Room, &run.Session, &run.Name, &run.Description, &run.Script, &run.Version, &run.Args, &profiles, &run.Inbox, &run.State, &run.Status, &statusAt, &run.Result, &run.Usage.Model, &run.Usage.InputTokens, &run.Usage.OutputTokens, &run.Usage.CacheReadTokens, &run.Usage.CacheWriteTokens, &run.ClientID, &started, &ended,
		&summary.Queued, &summary.Running, &summary.Done, &summary.Failed, &summary.Waiting, &nodes.InputTokens, &nodes.OutputTokens, &nodes.CacheReadTokens, &nodes.CacheWriteTokens)
	if err != nil {
		return summary, err
	}
	if err := json.Unmarshal([]byte(profiles), &run.Profiles); err != nil {
		return summary, err
	}
	summary.Run, summary.Room, summary.Session, summary.Name, summary.Description, summary.Profiles, summary.Inbox = run.ID, run.Room, run.Session, run.Name, run.Description, run.Profiles, run.Inbox
	summary.Version, summary.State, summary.Status, summary.Result = run.Version, run.State, run.Status, run.Result
	summary.Usage = run.Usage.Plus(nodes)
	summary.Started, summary.Ended = time.UnixMilli(started).UTC(), fromMillis(ended)
	return summary, nil
}

// Workflow2Summary reads one run with its counts and result.
func (s *Store) Workflow2Summary(ctx context.Context, id contract.WorkflowRunID) (contract.Workflow2Run, error) {
	return scanWorkflow2Summary(s.Read().QueryRowContext(ctx, "SELECT "+workflow2SummaryColumns+" FROM wf_runs wr WHERE wr.id=?", id))
}

// Workflow2List reads a room's runs, or one owner's, without results: live first, then the newest, at most 100.
func (s *Store) Workflow2List(ctx context.Context, room contract.RoomID, session contract.SessionID) ([]contract.Workflow2Run, error) {
	runs, err := queryAll(ctx, s.Read(), scanWorkflow2Summary, "SELECT "+workflow2SummaryColumns+" FROM wf_runs wr WHERE wr.room=? AND (?='' OR wr.session=?) ORDER BY wr.state IN ('running','idle') DESC,wr.started_at DESC,wr.id DESC LIMIT 100", room, session, session)
	for i := range runs {
		runs[i].Result = ""
	}
	return runs, err
}

// SetWorkflow2Status keeps a live run's status() line.
func (s *Store) SetWorkflow2Status(ctx context.Context, id contract.WorkflowRunID, text string, at time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "UPDATE wf_runs SET status=?,status_at=? WHERE id=? AND state IN ('running','idle')", text, at.UnixMilli(), id)
		return endedUnless(result, err)
	})
}

// endedUnless turns an update that changed nothing into ErrWorkflow2Ended.
func endedUnless(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		err = ErrWorkflow2Ended
	}
	return err
}

// refreshWorkflow2State sets a live persistent run idle when it has no work in hand and running when it has. It reports a change.
func refreshWorkflow2State(ctx context.Context, tx *sql.Tx, id contract.WorkflowRunID) (bool, error) {
	result, err := tx.ExecContext(ctx, `UPDATE wf_runs AS wr SET state=CASE WHEN `+workflow2Busy+` THEN 'running' ELSE 'idle' END WHERE wr.id=? AND wr.inbox=1 AND wr.state IN ('running','idle') AND wr.state!=CASE WHEN `+workflow2Busy+` THEN 'running' ELSE 'idle' END`, id)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// workflow2StateOf refreshes a run's state and reads it back: a persistent run with nothing in hand is idle from its start.
func workflow2StateOf(ctx context.Context, tx *sql.Tx, run *Workflow2Run) error {
	if _, err := refreshWorkflow2State(ctx, tx, run.ID); err != nil {
		return err
	}
	return tx.QueryRowContext(ctx, "SELECT state FROM wf_runs WHERE id=?", run.ID).Scan(&run.State)
}

// refreshInboxRuns refreshes the live run that holds an inbox name, if any.
func refreshInboxRuns(ctx context.Context, tx *sql.Tx, room contract.RoomID, name string) (contract.WorkflowRunID, error) {
	var id contract.WorkflowRunID
	err := tx.QueryRowContext(ctx, "SELECT id FROM wf_runs WHERE room=? AND name=? AND inbox=1 AND state IN ('running','idle')", room, name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	_, err = refreshWorkflow2State(ctx, tx, id)
	return id, err
}

// EndWorkflow2Run ends a live run: its unfinished nodes stop with reason, their agents' rows end, and the items it took wait again
// for the next run of the name. A version above 0 ends only that version of the run's script. It reports false when the run had
// already ended or runs another version.
func (s *Store) EndWorkflow2Run(ctx context.Context, id contract.WorkflowRunID, version int, state contract.Workflow2State, result, reason string, at time.Time) (bool, error) {
	ended := false
	err := s.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "UPDATE wf_runs SET state=?,result=?,ended_at=? WHERE id=? AND state IN ('running','idle') AND (?=0 OR version=?)", state, result, at.UnixMilli(), id, version, version)
		if err := endedUnless(res, err); err != nil {
			if errors.Is(err, ErrWorkflow2Ended) {
				return nil
			}
			return err
		}
		ended = true
		if _, err := tx.ExecContext(ctx, "UPDATE agents SET state=?,ended_at=? WHERE run=? AND state=?", contract.TurnStopped, at.UnixMilli(), id, AgentRunning); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM agent_conversations WHERE agent IN (SELECT id FROM agents WHERE run=?)", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE wf_nodes SET state=?,reason=?,ended_at=? WHERE run=? AND state IN ('queued','running')", contract.Workflow2NodeStopped, reason, at.UnixMilli(), id); err != nil {
			return err
		}
		for _, table := range []string{"wf_steers", "wf_node_steers"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE run=?", id); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "UPDATE wf_inbox SET state=?,run='',taken_at=0 WHERE run=? AND state=?", contract.Workflow2ItemWaiting, id, contract.Workflow2ItemTaken)
		return err
	})
	return ended, err
}

// Workflow2RunsToClose lists the live runs of closing sessions.
func (s *Store) Workflow2RunsToClose(ctx context.Context, sessions []contract.SessionID) ([]contract.WorkflowRunID, error) {
	data, err := json.Marshal(sessions)
	if err != nil {
		return nil, err
	}
	return listIDs[contract.WorkflowRunID](ctx, s.Read(), "SELECT id FROM wf_runs WHERE session IN (SELECT value FROM json_each(?)) AND state IN ('running','idle') ORDER BY started_at,id", string(data))
}

const workflow2NodeColumns = "run,key,seq,kind,label,phase,lane,item,name,profile,state,reason,agent,branch,commit_sha,tool_calls,last_activity,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens,started_at,ended_at"

func scanWorkflow2Node(row scanner) (contract.Workflow2Node, error) {
	var n contract.Workflow2Node
	var activity, started, ended int64
	err := row.Scan(&n.Run, &n.Key, &n.Seq, &n.Kind, &n.Label, &n.Phase, &n.Lane, &n.Item, &n.Name, &n.Profile, &n.State, &n.Reason, &n.Agent, &n.Branch, &n.Commit, &n.ToolCalls, &activity, &n.Usage.Model, &n.Usage.InputTokens, &n.Usage.OutputTokens, &n.Usage.CacheReadTokens, &n.Usage.CacheWriteTokens, &started, &ended)
	n.LastActivity, n.Started, n.Ended = fromMillis(activity), fromMillis(started), fromMillis(ended)
	return n, err
}

// Workflow2Nodes lists a run's nodes in the graph's order.
func (s *Store) Workflow2Nodes(ctx context.Context, run contract.WorkflowRunID) ([]contract.Workflow2Node, error) {
	return queryAll(ctx, s.Read(), scanWorkflow2Node, "SELECT "+workflow2NodeColumns+" FROM wf_nodes WHERE run=? ORDER BY seq", run)
}

func (s *Store) Workflow2Node(ctx context.Context, run contract.WorkflowRunID, key string) (contract.Workflow2Node, error) {
	return scanWorkflow2Node(s.Read().QueryRowContext(ctx, "SELECT "+workflow2NodeColumns+" FROM wf_nodes WHERE run=? AND key=?", run, key))
}

// Workflow2NodeOutput reads what a node row leaves out, for the node whose key is key, or else the one whose key starts with a
// key of 6 characters or more. It is ErrNotFound when there is none, and ErrWorkflow2Ambiguous when several keys start with it.
func (s *Store) Workflow2NodeOutput(ctx context.Context, run contract.WorkflowRunID, key string) (contract.Workflow2NodeResponse, error) {
	type found struct {
		exact bool
		out   contract.Workflow2NodeResponse
	}
	rows, err := queryAll(ctx, s.Read(), func(row scanner) (found, error) {
		var f found
		return f, row.Scan(&f.exact, &f.out.Detail, &f.out.Result, &f.out.RawText)
	}, "SELECT key=?,detail,result,raw_text FROM wf_nodes WHERE run=? AND (key=? OR ?>=6 AND substr(key,1,?)=?) ORDER BY key=? DESC LIMIT 2", key, run, key, len(key), len(key), key, key)
	switch {
	case err != nil:
		return contract.Workflow2NodeResponse{}, err
	case len(rows) == 0:
		return contract.Workflow2NodeResponse{}, ErrNotFound
	case len(rows) > 1 && !rows[0].exact:
		return contract.Workflow2NodeResponse{}, ErrWorkflow2Ambiguous
	}
	return rows[0].out, nil
}

// ErrWorkflow2Ambiguous is a key prefix that several of a run's nodes share.
var ErrWorkflow2Ambiguous = errors.New("several nodes' keys start with that")

// StartWorkflow2Node looks a node up and records its start. A done agent node answers with its saved result. A queued or running
// node stays as it is (a queued one starts unless the box still queues it), and keeps its agent while that agent's row runs. Any
// other node starts again; an agent node gets the agent newAgent, filed under the run and the node with no turn. changed says the
// node's row changed. A named agent node that starts takes the steers held for its name.
func (s *Store) StartWorkflow2Node(ctx context.Context, run Workflow2Run, req contract.Workflow2NodeStartRequest, newAgent contract.AgentID, at time.Time) (contract.Workflow2NodeStartResponse, bool, error) {
	var response contract.Workflow2NodeStartResponse
	changed := false
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if s.runtimeFenced() {
			return ErrRefreshBusy
		}
		var state contract.Workflow2NodeState
		var kind contract.Workflow2NodeKind
		var agent contract.AgentID
		var usage contract.Usage
		err := tx.QueryRowContext(ctx, "SELECT state,kind,agent,result,reason,raw_text,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens FROM wf_nodes WHERE run=? AND key=?", run.ID, req.Key).
			Scan(&state, &kind, &agent, &response.Result, &response.Reason, &response.RawText, &usage.InputTokens, &usage.OutputTokens, &usage.CacheReadTokens, &usage.CacheWriteTokens)
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if exists && state == contract.Workflow2NodeDone && kind == contract.Workflow2Agent && req.Kind == contract.Workflow2Agent {
			response.State, response.Agent = state, agent
			return nil
		}
		response.Result, response.Reason, response.RawText = "", "", ""
		next := contract.Workflow2NodeRunning
		if req.Queued {
			next = contract.Workflow2NodeQueued
		}
		started := at.UnixMilli()
		if req.Queued {
			started = 0
		}
		if exists && (state == contract.Workflow2NodeQueued || state == contract.Workflow2NodeRunning) {
			response.Restarted = state == contract.Workflow2NodeRunning
			if state == contract.Workflow2NodeQueued && !req.Queued {
				changed = true
				if _, err := tx.ExecContext(ctx, "UPDATE wf_nodes SET state=?,started_at=? WHERE run=? AND key=?", next, started, run.ID, req.Key); err != nil {
					return err
				}
			}
		} else {
			changed = true
			if exists {
				// The earlier attempt's usage stays the run's.
				if _, err := tx.ExecContext(ctx, "UPDATE wf_runs SET input_tokens=input_tokens+?,output_tokens=output_tokens+?,cache_read_tokens=cache_read_tokens+?,cache_write_tokens=cache_write_tokens+? WHERE id=?", usage.InputTokens, usage.OutputTokens, usage.CacheReadTokens, usage.CacheWriteTokens, run.ID); err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, "UPDATE wf_nodes SET kind=?,label=?,phase=?,lane=?,item=?,name=?,profile=?,detail=?,state=?,reason='',result='',raw_text='',branch='',commit_sha='',tool_calls=0,last_activity=0,progress_offset=0,model='',input_tokens=0,output_tokens=0,cache_read_tokens=0,cache_write_tokens=0,started_at=?,ended_at=0 WHERE run=? AND key=?",
					req.Kind, req.Label, req.Phase, req.Lane, req.Item, req.Name, req.Profile, req.Detail, next, started, run.ID, req.Key)
			} else {
				_, err = tx.ExecContext(ctx, "INSERT INTO wf_nodes(run,key,seq,kind,label,phase,lane,item,name,profile,detail,state,started_at) VALUES(?,?,(SELECT COALESCE(MAX(seq),0)+1 FROM wf_nodes WHERE run=?),?,?,?,?,?,?,?,?,?,?)",
					run.ID, req.Key, run.ID, req.Kind, req.Label, req.Phase, req.Lane, req.Item, req.Name, req.Profile, req.Detail, next, started)
			}
			if err != nil {
				return err
			}
			agent = ""
		}
		if req.Kind == contract.Workflow2Agent {
			running := false
			if agent != "" {
				if err := tx.QueryRowContext(ctx, "SELECT state=? FROM agents WHERE id=?", AgentRunning, agent).Scan(&running); err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			if !running {
				agent, changed = newAgent, true
				name := req.Name
				if name == "" {
					name = req.Label
				}
				if _, err := tx.ExecContext(ctx, "INSERT INTO agents(id,session,turn,name,state,started_at,run,node) VALUES(?,?,'',?,?,?,?,?)", agent, run.Session, name, AgentRunning, at.UnixMilli(), run.ID, req.Key); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, "UPDATE wf_nodes SET agent=?,progress_offset=0 WHERE run=? AND key=?", agent, run.ID, req.Key); err != nil {
					return err
				}
			}
			// A retried registration can fill in a pre-migration attempt but cannot
			// widen the original grant, even when a queued node takes its slot.
			if grant := req.Grant; grant != nil {
				if _, err := tx.ExecContext(ctx, "INSERT INTO agent_grants(agent,dir,read_only) VALUES(?,?,?) ON CONFLICT(agent) DO NOTHING", agent, grant.Cwd, grant.ReadOnly); err != nil {
					return err
				}
			}
			response.Agent = agent
			// A node the box restarts gets again what its parent sent it while it ran, which its new turn has not seen.
			if response.Restarted && !req.Queued {
				if response.Steers, err = listIDs[string](ctx, tx, "SELECT text FROM wf_node_steers WHERE run=? AND node=? ORDER BY id", run.ID, req.Key); err != nil {
					return err
				}
			}
			// A named agent's turn begins: it takes the steers held for its name, once.
			if req.Name != "" && !req.Queued {
				held, err := listIDs[string](ctx, tx, "SELECT text FROM wf_steers WHERE run=? AND name=? ORDER BY id", run.ID, req.Name)
				if err != nil {
					return err
				}
				response.Steers = append(response.Steers, held...)
				if _, err := tx.ExecContext(ctx, "DELETE FROM wf_steers WHERE run=? AND name=?", run.ID, req.Name); err != nil {
					return err
				}
			}
		}
		if changed {
			_, err = refreshWorkflow2State(ctx, tx, run.ID)
		}
		return err
	})
	return response, changed, err
}

// workflow2RawTextBytes bounds a failed agent's saved last text.
const workflow2RawTextBytes = 1 << 20

// EndWorkflow2Node records the outcome of a queued or running node, and ends its agent's row.
func (s *Store) EndWorkflow2Node(ctx context.Context, run contract.WorkflowRunID, req contract.Workflow2NodeEndRequest, at time.Time) error {
	if len(req.RawText) > workflow2RawTextBytes {
		req.RawText = req.RawText[:workflow2RawTextBytes]
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		var agent contract.AgentID
		err := tx.QueryRowContext(ctx, "UPDATE wf_nodes SET state=?,result=?,reason=?,raw_text=?,branch=?,commit_sha=?,tool_calls=MAX(tool_calls,?),model=?,input_tokens=?,output_tokens=?,cache_read_tokens=?,cache_write_tokens=?,ended_at=? WHERE run=? AND key=? AND state IN ('queued','running') RETURNING agent",
			req.State, req.Result, req.Reason, req.RawText, req.Branch, req.Commit, req.ToolCalls, req.Usage.Model, req.Usage.InputTokens, req.Usage.OutputTokens, req.Usage.CacheReadTokens, req.Usage.CacheWriteTokens, at.UnixMilli(), run, req.Key).Scan(&agent)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrWorkflow2Ended
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM wf_node_steers WHERE run=? AND node=?", run, req.Key); err != nil {
			return err
		}
		outcome := contract.TurnCompleted
		switch req.State {
		case contract.Workflow2NodeFailed:
			outcome = contract.TurnFailed
		case contract.Workflow2NodeStopped:
			outcome = contract.TurnStopped
		}
		// If the node ended before its provider reported settlement, the
		// attempt's native state is uncertain even for a named worker.
		if _, err := tx.ExecContext(ctx, "DELETE FROM agent_conversations WHERE agent=?1 AND (name LIKE 'once-%' OR (provider<>'' AND EXISTS (SELECT 1 FROM agents WHERE id=?1 AND state='running')))", agent); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE agents SET state=?,ended_at=?,model=?,input_tokens=?,output_tokens=?,cache_read_tokens=?,cache_write_tokens=? WHERE id=? AND state=?", outcome, at.UnixMilli(), req.Usage.Model, req.Usage.InputTokens, req.Usage.OutputTokens, req.Usage.CacheReadTokens, req.Usage.CacheWriteTokens, agent, AgentRunning); err != nil {
			return err
		}
		_, err = refreshWorkflow2State(ctx, tx, run)
		return err
	})
}

// Workflow2Progress advances a running agent node from its transcript: tool calls and the time of the last record.
func (s *Store) Workflow2Progress(ctx context.Context, run contract.WorkflowRunID, key string, offset int64, toolCalls int, at time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE wf_nodes SET progress_offset=?,tool_calls=tool_calls+?,last_activity=MAX(last_activity,?) WHERE run=? AND key=? AND state='running' AND progress_offset<?", offset, toolCalls, at.UnixMilli(), run, key, offset)
		return err
	})
}

// Workflow2AgentNode is the running node of a run agent whose transcript is path, and where its progress stands.
type Workflow2AgentNode struct {
	Run      contract.WorkflowRunID
	Key      string
	Agent    contract.AgentID
	Room     contract.RoomID
	Start    int64 // where the agent's turn begins in the file
	Progress int64
}

// RunningWorkflow2Agents lists the running agent nodes of the session whose agents write to path.
func (s *Store) RunningWorkflow2Agents(ctx context.Context, session contract.SessionID, path string) ([]Workflow2AgentNode, error) {
	return queryAll(ctx, s.Read(), func(row scanner) (Workflow2AgentNode, error) {
		var n Workflow2AgentNode
		err := row.Scan(&n.Run, &n.Key, &n.Agent, &n.Room, &n.Start, &n.Progress)
		return n, err
	}, "SELECT n.run,n.key,n.agent,r.room,a.start_offset,n.progress_offset FROM agents a JOIN wf_nodes n ON n.run=a.run AND n.key=a.node AND n.agent=a.id JOIN wf_runs r ON r.id=n.run WHERE a.session=? AND a.transcript=? AND a.run!='' AND n.state='running'", session, path)
}

const workflow2ItemColumns = "id,name,key,from_kind,from_id,sub,text,data,event,state,run,stage,reason,created_at,ended_at"

func scanWorkflow2Item(row scanner) (contract.Workflow2Item, error) {
	var item contract.Workflow2Item
	var fromID, data, event string
	var created, ended int64
	err := row.Scan(&item.ID, &item.Name, &item.Key, &item.From.Kind, &fromID, &item.Subscription, &item.Text, &data, &event, &item.State, &item.Run, &item.Stage, &item.Reason, &created, &ended)
	if err != nil {
		return item, err
	}
	switch item.From.Kind {
	case contract.PrincipalSession:
		item.From.Session = contract.SessionID(fromID)
	case contract.PrincipalOwner:
		item.From.Device = contract.DeviceID(fromID)
	}
	if data != "" {
		item.Data = json.RawMessage(data)
	}
	if event != "" {
		item.Event = new(contract.Event)
		if err := json.Unmarshal([]byte(event), item.Event); err != nil {
			return item, err
		}
	}
	item.Created, item.Ended = time.UnixMilli(created).UTC(), fromMillis(ended)
	return item, nil
}

// Workflow2NewItem is an item to add to an inbox. Event is a subscription's event, as the item carries it. Latest replaces a
// waiting item of the same key rather than adding one.
type Workflow2NewItem struct {
	ID           contract.WorkflowItemID
	Room         contract.RoomID
	Name         string
	Key          string
	From         contract.Principal
	Subscription contract.SubscriptionID
	Text         string
	Data         string
	Event        *contract.Event
	Latest       bool
	At           time.Time
}

// Workflow2Added says what adding an item did: the item that holds it (a replaced item keeps its ID), how many of the oldest waiting
// items the backstop dropped, and the live run that holds the name, if one does.
type Workflow2Added struct {
	Item     contract.WorkflowItemID
	Replaced bool
	Dropped  int
	Run      contract.WorkflowRunID
}

// AddWorkflow2Item adds an item to an inbox, which keeps at most Workflow2InboxLimit waiting.
func (s *Store) AddWorkflow2Item(ctx context.Context, item Workflow2NewItem) (Workflow2Added, error) {
	var added Workflow2Added
	err := s.Write(ctx, func(tx *sql.Tx) error {
		var err error
		added, err = addWorkflow2Item(ctx, tx, item)
		return err
	})
	return added, err
}

func addWorkflow2Item(ctx context.Context, tx *sql.Tx, item Workflow2NewItem) (Workflow2Added, error) {
	added := Workflow2Added{Item: item.ID}
	var event []byte
	if item.Event != nil {
		var err error
		if event, err = json.Marshal(item.Event); err != nil {
			return added, err
		}
	}
	var fromID string
	switch item.From.Kind {
	case contract.PrincipalSession:
		fromID = string(item.From.Session)
	case contract.PrincipalOwner:
		fromID = string(item.From.Device)
	}
	err := func() error {
		if item.Latest && item.Key != "" {
			err := tx.QueryRowContext(ctx, "UPDATE wf_inbox SET from_kind=?,from_id=?,sub=?,text=?,data=?,event=? WHERE id=(SELECT id FROM wf_inbox WHERE room=? AND name=? AND key=? AND state='waiting' ORDER BY rowid LIMIT 1) RETURNING id",
				item.From.Kind, fromID, item.Subscription, item.Text, item.Data, string(event), item.Room, item.Name, item.Key).Scan(&added.Item)
			if err == nil {
				added.Replaced = true
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if !added.Replaced {
			if _, err := tx.ExecContext(ctx, "INSERT INTO wf_inbox(id,room,name,key,from_kind,from_id,sub,text,data,event,state,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)",
				item.ID, item.Room, item.Name, item.Key, item.From.Kind, fromID, item.Subscription, item.Text, item.Data, string(event), contract.Workflow2ItemWaiting, item.At.UnixMilli()); err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, "DELETE FROM wf_inbox WHERE id IN (SELECT id FROM wf_inbox WHERE room=? AND name=? AND state='waiting' ORDER BY rowid DESC LIMIT -1 OFFSET ?)", item.Room, item.Name, Workflow2InboxLimit)
			if err != nil {
				return err
			}
			dropped, err := result.RowsAffected()
			if err != nil {
				return err
			}
			added.Dropped = int(dropped)
		}
		var err error
		added.Run, err = refreshInboxRuns(ctx, tx, item.Room, item.Name)
		return err
	}()
	return added, err
}

// TakeWorkflow2Items hands a live persistent run up to max waiting items, oldest first, or with retake every item it took and
// never ended, whatever max says. changed says the run's state changed.
func (s *Store) TakeWorkflow2Items(ctx context.Context, run Workflow2Run, max int, retake bool, at time.Time) ([]contract.Workflow2Item, bool, error) {
	var items []contract.Workflow2Item
	changed := false
	err := s.Write(ctx, func(tx *sql.Tx) error {
		// Keep arrivals durable and unclaimed. An idle script polls again
		// after a fence expires, without failing the run or losing its input.
		if s.runtimeFenced() {
			return nil
		}
		var live bool
		if err := tx.QueryRowContext(ctx, "SELECT state IN ('running','idle') AND inbox=1 FROM wf_runs WHERE id=?", run.ID).Scan(&live); err != nil {
			return err
		}
		if !live {
			return ErrWorkflow2Ended
		}
		var err error
		if retake {
			items, err = queryAll(ctx, tx, scanWorkflow2Item, "SELECT "+workflow2ItemColumns+" FROM wf_inbox WHERE run=? AND state='taken' ORDER BY rowid", run.ID)
			return err
		}
		ids, err := listIDs[contract.WorkflowItemID](ctx, tx, "SELECT id FROM wf_inbox WHERE room=? AND name=? AND state='waiting' ORDER BY rowid LIMIT ?", run.Room, run.Name, max)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			changed, err = refreshWorkflow2State(ctx, tx, run.ID)
			return err
		}
		data, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE wf_inbox SET state='taken',run=?,taken_at=? WHERE id IN (SELECT value FROM json_each(?))", run.ID, at.UnixMilli(), string(data)); err != nil {
			return err
		}
		if items, err = queryAll(ctx, tx, scanWorkflow2Item, "SELECT "+workflow2ItemColumns+" FROM wf_inbox WHERE id IN (SELECT value FROM json_each(?)) ORDER BY rowid", string(data)); err != nil {
			return err
		}
		changed, err = refreshWorkflow2State(ctx, tx, run.ID)
		return err
	})
	return items, changed, err
}

// EndWorkflow2Item ends an item the run took. Its nodes still queued or running stop, with their agents' rows: nothing waits on them
// once the item's chain has ended, as when a restarted script never asked for a key again; stopped lists their keys. Its nodes'
// saved results go, since a later item never asks for them, and a run keeps the nodes of its newest workflow2KeptItems ended items
// only: the older ones' usage stays the run's.
func (s *Store) EndWorkflow2Item(ctx context.Context, run contract.WorkflowRunID, id contract.WorkflowItemID, state contract.Workflow2ItemState, stage, reason string, at time.Time) (item contract.Workflow2Item, stopped []string, err error) {
	err = s.Write(ctx, func(tx *sql.Tx) error {
		var err error
		item, err = scanWorkflow2Item(tx.QueryRowContext(ctx, "UPDATE wf_inbox SET state=?,stage=?,reason=?,ended_at=? WHERE id=? AND run=? AND state='taken' RETURNING "+workflow2ItemColumns, state, stage, reason, at.UnixMilli(), id, run))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrWorkflow2Ended
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM agent_conversations WHERE (name LIKE 'once-%' OR (provider<>'' AND agent IN (SELECT id FROM agents WHERE state='running'))) AND agent IN (SELECT agent FROM wf_nodes WHERE run=? AND item=? AND state IN ('queued','running'))", run, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE agents SET state=?,ended_at=? WHERE state=? AND id IN (SELECT agent FROM wf_nodes WHERE run=? AND item=? AND state IN ('queued','running') AND agent!='')", contract.TurnStopped, at.UnixMilli(), AgentRunning, run, id); err != nil {
			return err
		}
		if stopped, err = listIDs[string](ctx, tx, "UPDATE wf_nodes SET state=?,reason=?,ended_at=? WHERE run=? AND item=? AND state IN ('queued','running') RETURNING key", contract.Workflow2NodeStopped, "its item ended", at.UnixMilli(), run, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE wf_nodes SET result='',raw_text='' WHERE run=? AND item=?", run, id); err != nil {
			return err
		}
		old := "SELECT id FROM wf_inbox WHERE run=?1 AND state IN ('done','failed') ORDER BY rowid DESC LIMIT -1 OFFSET ?2"
		if _, err := tx.ExecContext(ctx, "UPDATE wf_runs SET input_tokens=input_tokens+(SELECT COALESCE(SUM(input_tokens),0) FROM wf_nodes WHERE run=?1 AND item IN ("+old+")),output_tokens=output_tokens+(SELECT COALESCE(SUM(output_tokens),0) FROM wf_nodes WHERE run=?1 AND item IN ("+old+")),cache_read_tokens=cache_read_tokens+(SELECT COALESCE(SUM(cache_read_tokens),0) FROM wf_nodes WHERE run=?1 AND item IN ("+old+")),cache_write_tokens=cache_write_tokens+(SELECT COALESCE(SUM(cache_write_tokens),0) FROM wf_nodes WHERE run=?1 AND item IN ("+old+")) WHERE id=?1", run, workflow2KeptItems); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM wf_nodes WHERE run=?1 AND item IN ("+old+")", run, workflow2KeptItems); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM wf_inbox WHERE id IN ("+old+")", run, workflow2KeptItems); err != nil {
			return err
		}
		_, err = refreshWorkflow2State(ctx, tx, run)
		return err
	})
	return item, stopped, err
}

// Workflow2Item reads one item.
func (s *Store) Workflow2Item(ctx context.Context, id contract.WorkflowItemID) (contract.Workflow2Item, error) {
	return scanWorkflow2Item(s.Read().QueryRowContext(ctx, "SELECT "+workflow2ItemColumns+" FROM wf_inbox WHERE id=?", id))
}

// Workflow2Items reads a persistent run's newest limit items, or those older than before: the ones it took and the ones waiting
// for its name.
func (s *Store) Workflow2Items(ctx context.Context, run Workflow2Run, limit int, before contract.WorkflowItemID) ([]contract.Workflow2Item, error) {
	if !run.Inbox {
		return []contract.Workflow2Item{}, nil
	}
	return queryAll(ctx, s.Read(), scanWorkflow2Item, "SELECT "+workflow2ItemColumns+" FROM wf_inbox WHERE room=? AND name=? AND (run=? OR state='waiting') AND (?='' OR rowid<(SELECT rowid FROM wf_inbox WHERE id=?)) ORDER BY rowid DESC LIMIT ?", run.Room, run.Name, run.ID, before, before, limit)
}

// KeepWorkflow2Steer records a steer the box was given for a running node, which a restart of the node gives again.
func (s *Store) KeepWorkflow2Steer(ctx context.Context, run contract.WorkflowRunID, key, text string, at time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO wf_node_steers(run,node,text,created_at) SELECT run,key,?,? FROM wf_nodes WHERE run=? AND key=? AND state IN ('queued','running')", text, at.UnixMilli(), run, key)
		return err
	})
}

// HoldWorkflow2Steer keeps a steer for a live run's named agent with no node running, until that agent's next node starts.
func (s *Store) HoldWorkflow2Steer(ctx context.Context, run contract.WorkflowRunID, name, text string, at time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "INSERT INTO wf_steers(run,name,text,created_at) SELECT id,?,?,? FROM wf_runs WHERE id=? AND state IN ('running','idle')", name, text, at.UnixMilli(), run)
		return endedUnless(result, err)
	})
}

// InboxWaiting is an inbox with items waiting and no live run to take them.
type InboxWaiting struct {
	Name    string
	Waiting int
}

// InboxesWithNoRun lists a room's inboxes that have items waiting and no live run holding their name, by name.
func (s *Store) InboxesWithNoRun(ctx context.Context, room contract.RoomID) ([]InboxWaiting, error) {
	return queryAll(ctx, s.Read(), func(row scanner) (inbox InboxWaiting, err error) {
		err = row.Scan(&inbox.Name, &inbox.Waiting)
		return
	}, "SELECT i.name,COUNT(*) FROM wf_inbox i WHERE i.room=? AND i.state='waiting' AND NOT EXISTS (SELECT 1 FROM wf_runs wr WHERE wr.room=i.room AND wr.name=i.name AND wr.inbox=1 AND wr.state IN ('running','idle')) GROUP BY i.name ORDER BY i.name", room)
}

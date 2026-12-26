package store

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
)

const schemaVersion = 169

const agentsTable = `CREATE TABLE agents (id TEXT PRIMARY KEY, session TEXT NOT NULL REFERENCES sessions(id), turn TEXT NOT NULL, name TEXT NOT NULL, state TEXT NOT NULL, transcript TEXT NOT NULL DEFAULT '', start_offset INTEGER NOT NULL DEFAULT 0, started_at INTEGER NOT NULL, ended_at INTEGER NOT NULL DEFAULT 0, model TEXT NOT NULL DEFAULT '', input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0, cache_read_tokens INTEGER NOT NULL DEFAULT 0, cache_write_tokens INTEGER NOT NULL DEFAULT 0)`

// A session's list of steps. changed_at is when it last changed, nudged and told say what Dyna did about it since, and
// nudges counts the nudges since somebody else wrote to the session. asked is the turn in which
// a session without a list was asked for one.
const todosTable = `CREATE TABLE todos (session TEXT PRIMARY KEY REFERENCES sessions(id), steps TEXT NOT NULL DEFAULT '[]', changed_at INTEGER NOT NULL DEFAULT 0, nudged INTEGER NOT NULL DEFAULT 0, told INTEGER NOT NULL DEFAULT 0, nudges INTEGER NOT NULL DEFAULT 0, asked TEXT NOT NULL DEFAULT '')`

// Every schema change adds an entry here and updates schema.sql. A store below floorVersion stops at floorCommit, so
// steps below the floor go when the floor moves. Later steps are ordinary.
var steps = map[int][]string{
	168: {
		`CREATE TABLE IF NOT EXISTS transcript_commentary (id INTEGER PRIMARY KEY, room TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE, session TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE, turn TEXT NOT NULL REFERENCES turns(id) ON DELETE CASCADE, message TEXT NOT NULL, seq INTEGER NOT NULL, at INTEGER NOT NULL, text TEXT NOT NULL, UNIQUE(turn,message))`,
		`CREATE INDEX IF NOT EXISTS commentary_window ON transcript_commentary(room,seq)`,
	},
	167: {
		`ALTER TABLE sessions ADD COLUMN old_name TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN soul TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE votes (id TEXT PRIMARY KEY, room TEXT NOT NULL REFERENCES rooms(id), by_kind TEXT NOT NULL, by_id TEXT NOT NULL, question TEXT NOT NULL, closes_at INTEGER NOT NULL, closed_at INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE vote_answers (vote TEXT NOT NULL REFERENCES votes(id) ON DELETE CASCADE, session TEXT NOT NULL REFERENCES sessions(id), answer TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '', at INTEGER NOT NULL, PRIMARY KEY(vote, session))`,
		// An active goal's open items become its holder's list. They count as nudged and told until the
		// list changes, so the update wakes nobody. The goal tables stay, so the version before this one still runs.
		todosTable,
		`INSERT INTO todos(session,steps,changed_at,nudged,told) SELECT session,json_group_array(json_object('text',text,'state','open','since',strftime('%Y-%m-%dT%H:%M:%SZ',at/1000,'unixepoch'))),MAX(at),1,1 FROM (
			SELECT g.session session,i.text text,i.updated_at at,ROW_NUMBER() OVER (PARTITION BY g.session ORDER BY g.number,i.number) place
			FROM goals g JOIN goal_items i ON i.room=g.room AND i.goal=g.number JOIN sessions s ON s.id=g.session
			WHERE g.state='active' AND i.state='open' AND s.closed_at IS NULL AND NOT EXISTS (SELECT 1 FROM goal_items c WHERE c.room=i.room AND c.goal=i.goal AND c.parent=i.number AND c.state='open')
			ORDER BY g.session,place) WHERE place<=12 GROUP BY session`,
	},
	166: {`ALTER TABLE rooms ADD COLUMN wants TEXT NOT NULL DEFAULT ''`},
	165: {`DROP TABLE IF EXISTS visuals`},
	164: {
		`ALTER TABLE agents ADD COLUMN dispatch_digest BLOB`,
		`ALTER TABLE agents ADD COLUMN result TEXT NOT NULL DEFAULT ''`,
	},
	// Existing holds already sent their notice. Preserve their reset without rearming it.
	163: {
		`ALTER TABLE agy_limits ADD COLUMN denied_at INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE agy_limits ADD COLUMN last_denial INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE agy_limits ADD COLUMN notice_room TEXT REFERENCES rooms(id) ON DELETE SET NULL`,
		`ALTER TABLE agy_limits ADD COLUMN notice_sent INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE provider_activations ADD COLUMN quota_room TEXT REFERENCES rooms(id) ON DELETE SET NULL`,
	},
	162: {`CREATE TABLE IF NOT EXISTS provider_refreshes (generation INTEGER PRIMARY KEY, provider TEXT NOT NULL, account TEXT NOT NULL, workers BLOB)`},
	161: {`CREATE TABLE IF NOT EXISTS runtime_checkpoints (session TEXT NOT NULL REFERENCES sessions(id), agent TEXT NOT NULL, generation TEXT NOT NULL, profile TEXT NOT NULL, target INTEGER NOT NULL, summary TEXT NOT NULL, PRIMARY KEY(session,agent))`},
	// Old receipts do not identify which attempt confirmed the delivery.
	160: {`ALTER TABLE conversation_receipts ADD COLUMN confirmed_turn TEXT`},
	// The activation that spent this input's one automatic recovery wake.
	159: {
		`ALTER TABLE deliveries ADD COLUMN runtime_retry INTEGER NOT NULL DEFAULT 0`,
		// The old purge guard could leave a confirmed hold in a close retry,
		// or only in its event after a later failure or offline abandonment.
		// Preserve exactly those allocations still awaiting removal. A box
		// that has since resumed no longer belongs to that close.
		`CREATE TEMP TABLE held_removals AS
 WITH reasons(reason) AS (VALUES
 ('workspace held: historical Antigravity state requires owner attention before removal'),
 ('legacy agy mounts held: owner must preserve the workspace and retire the stopped container before retrying')),
 changes AS NOT MATERIALIZED (SELECT seq,room,from_kind,at,CAST(body AS TEXT) AS body FROM events WHERE type='box.changed'),
 holds(host,box,room,session,at) AS (
 SELECT b.host,b.id,s.room,b.session,b.updated_at FROM boxes b JOIN sessions s ON s.id=b.session
 WHERE b.state='closing' AND b.reason IN reasons
 UNION ALL
 SELECT body->>'host',body->>'box',room,body->>'session',at FROM changes e
 WHERE from_kind='engine' AND body->>'reason' IN reasons AND body->>'from'='closing' AND body->>'to'='closing'
 AND NOT EXISTS (SELECT 1 FROM changes n WHERE n.room=e.room AND n.seq>e.seq
 AND n.body->>'box'=e.body->>'box' AND n.body->>'to' NOT IN ('closing','deleted'))),
 targets(host,box,room,slice) AS (
 SELECT b.host,b.id,s.room,b.slice FROM boxes b JOIN sessions s ON s.id=b.session WHERE b.state='closing'
 UNION ALL SELECT host,box,room,slice FROM room_leftovers WHERE box!='')
 SELECT t.host,t.box,t.room,h.session,t.slice,max(h.at) AS at FROM targets t JOIN holds h USING(host,box,room)
 LEFT JOIN boxes b ON b.id=t.box
 WHERE b.id IS NULL OR (b.session=h.session AND b.state IN ('closing','deleted') AND b.want IN ('close','discard'))
 GROUP BY t.host,t.box`,
		// A missing registration must fail the upgrade, not lose the hold.
		`INSERT INTO retained_boxes(host,registration,box,room,session,slice,replacement,retired_at)
 SELECT t.host,(SELECT r.id FROM host_registrations r JOIN hosts h ON h.name=r.host AND h.ssh=r.ssh WHERE r.host=t.host AND r.closed_at=0),
 t.box,t.room,t.session,t.slice,'',t.at FROM held_removals t WHERE true ON CONFLICT(host,box) DO NOTHING`,
		`DELETE FROM room_leftovers WHERE (host,box,room) IN (SELECT host,box,room FROM held_removals)`,
		// Detach the retired allocation so the normal close pass sees the
		// deleted box and finishes the session without contacting its host.
		`UPDATE boxes SET host=NULL,state='deleted',due_at=0 WHERE (host,id) IN (SELECT host,box FROM held_removals)`,
		`DROP TABLE held_removals`,
	},
	// Before its first tick a standing mandate has no goal. Preserve finite membership while relaxing that column.
	158: {
		`CREATE TEMP TABLE saved_members AS SELECT * FROM task_sessions`,
		`DROP TABLE task_sessions`,
		`CREATE TEMP TABLE saved_cycles AS SELECT * FROM task_cycles`,
		`DROP TABLE task_cycles`,
		`CREATE TABLE task_cycles (lead TEXT PRIMARY KEY REFERENCES sessions(id), room TEXT NOT NULL, client_id TEXT NOT NULL, goal INTEGER, started_at INTEGER NOT NULL, deadline INTEGER NOT NULL, state TEXT NOT NULL, ended_at INTEGER NOT NULL DEFAULT 0, FOREIGN KEY(room,goal) REFERENCES goals(room,number) ON DELETE CASCADE, UNIQUE(room,goal), UNIQUE(room,client_id))`,
		`INSERT INTO task_cycles SELECT * FROM saved_cycles`,
		`DROP TABLE saved_cycles`,
		`CREATE INDEX task_deadlines ON task_cycles(deadline) WHERE state='running'`,
		`CREATE TABLE task_sessions (session TEXT PRIMARY KEY REFERENCES sessions(id), lead TEXT NOT NULL REFERENCES task_cycles(lead) ON DELETE CASCADE)`,
		`INSERT INTO task_sessions SELECT * FROM saved_members`,
		`DROP TABLE saved_members`,
		`CREATE INDEX task_members ON task_sessions(lead)`,
		`CREATE TABLE IF NOT EXISTS standing_tasks (lead TEXT PRIMARY KEY REFERENCES task_cycles(lead) ON DELETE CASCADE, cycle INTEGER NOT NULL, state TEXT NOT NULL, every_ms INTEGER NOT NULL, duration_ms INTEGER NOT NULL, due_at INTEGER NOT NULL, goal_text TEXT NOT NULL, done_when TEXT NOT NULL, brief TEXT NOT NULL, problem TEXT NOT NULL DEFAULT '', settlement INTEGER NOT NULL DEFAULT 0, proved_box TEXT NOT NULL DEFAULT '', proved_registration INTEGER NOT NULL DEFAULT 0, proved_launch INTEGER NOT NULL DEFAULT 0, proved_update INTEGER NOT NULL DEFAULT 0)`,
		`CREATE INDEX IF NOT EXISTS standing_due ON standing_tasks(state,due_at)`,
		`CREATE TABLE IF NOT EXISTS standing_history (lead TEXT NOT NULL REFERENCES standing_tasks(lead) ON DELETE CASCADE, cycle INTEGER NOT NULL, goal INTEGER NOT NULL, started_at INTEGER NOT NULL, deadline INTEGER NOT NULL, ended_at INTEGER NOT NULL, outcome TEXT NOT NULL, summary TEXT NOT NULL, PRIMARY KEY(lead,cycle))`,
	},
	157: {`CREATE TABLE IF NOT EXISTS loaded_skills (session TEXT NOT NULL REFERENCES sessions(id), name TEXT NOT NULL, pending_generation TEXT NOT NULL, PRIMARY KEY(session,name))`},
	// Existing goals stay untimed. A dedicated task lead and its descendants share one deadline.
	156: {
		`CREATE TABLE IF NOT EXISTS task_cycles (lead TEXT PRIMARY KEY REFERENCES sessions(id), room TEXT NOT NULL, client_id TEXT NOT NULL, goal INTEGER NOT NULL, started_at INTEGER NOT NULL, deadline INTEGER NOT NULL, state TEXT NOT NULL, ended_at INTEGER NOT NULL DEFAULT 0, FOREIGN KEY(room,goal) REFERENCES goals(room,number) ON DELETE CASCADE, UNIQUE(room,goal), UNIQUE(room,client_id))`,
		`CREATE INDEX IF NOT EXISTS task_deadlines ON task_cycles(deadline) WHERE state='running'`,
		`CREATE TABLE IF NOT EXISTS task_sessions (session TEXT PRIMARY KEY REFERENCES sessions(id), lead TEXT NOT NULL REFERENCES task_cycles(lead) ON DELETE CASCADE)`,
		`CREATE INDEX IF NOT EXISTS task_members ON task_sessions(lead)`,
	},
	155: {`CREATE TABLE IF NOT EXISTS vibe_accounts (id TEXT PRIMARY KEY, label TEXT NOT NULL, created INTEGER NOT NULL)`},
	// An earlier retry's provider cannot be inferred from the session's current conversation.
	154: {`ALTER TABLE model_retry_inputs ADD COLUMN activation INTEGER NOT NULL DEFAULT 0`},
	// Only matching open registrations have a known role. A retired route
	// carries that fact forward; earlier history and holds stay unclassified.
	153: {
		`ALTER TABLE agy_cutover ADD COLUMN begin_ledger INTEGER`,
		`ALTER TABLE agy_cutover_hosts ADD COLUMN exec_identity BLOB CHECK(exec_identity IS NULL OR (verified=0 AND length(exec_identity)=32))`,
		`ALTER TABLE host_registrations ADD COLUMN exec_only_seen INTEGER NOT NULL DEFAULT 0`,
		`UPDATE host_registrations SET exec_only_seen=1 WHERE closed_at=0 AND EXISTS(SELECT 1 FROM hosts h WHERE h.name=host_registrations.host AND h.ssh=host_registrations.ssh AND h.exec_only)`,
		`CREATE INDEX host_registrations_exec_route ON host_registrations(ssh) WHERE exec_only_seen=1`,
		`CREATE TRIGGER host_registration_exec AFTER INSERT ON host_registrations WHEN new.closed_at=0 AND EXISTS(SELECT 1 FROM hosts WHERE name=new.host AND ssh=new.ssh AND exec_only) BEGIN UPDATE host_registrations SET exec_only_seen=1 WHERE id=new.id; END`,
	},
	// No backfill: a turn dispatched by a previous engine may have already run.
	152: {
		`CREATE TABLE IF NOT EXISTS runtime_admissions (turn TEXT PRIMARY KEY REFERENCES turns(id))`,
		`CREATE TRIGGER IF NOT EXISTS runtime_admissions_end AFTER UPDATE OF ended_at ON turns WHEN new.ended_at IS NOT NULL BEGIN DELETE FROM runtime_admissions WHERE turn=new.id; END`,
	},
	// The Antigravity cutover reserves each box namespace that still holds legacy agy state, whole and inert, as it found
	// it, for good.
	151: {
		`ALTER TABLE retained_boxes ADD COLUMN epoch INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE retained_boxes ADD COLUMN digest TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE retained_boxes ADD COLUMN cutover TEXT NOT NULL DEFAULT ''`,
	},
	// The Dyna tool invocations a runtime's turn had the engine run, kept only while the turn or agent attempt is open. A turn
	// is deleted only with its room, after its session closed and ended it; an agent may still run then.
	150: {
		`CREATE TABLE IF NOT EXISTS runtime_tool_claims (turn TEXT NOT NULL, invocation BLOB NOT NULL, PRIMARY KEY(turn, invocation)) WITHOUT ROWID`,
		`CREATE TRIGGER IF NOT EXISTS runtime_tool_claims_turn_end AFTER UPDATE OF ended_at ON turns WHEN new.ended_at IS NOT NULL BEGIN DELETE FROM runtime_tool_claims WHERE turn=new.id; END`,
		`CREATE TRIGGER IF NOT EXISTS runtime_tool_claims_agent_end AFTER UPDATE OF state ON agents WHEN new.state<>'running' BEGIN DELETE FROM runtime_tool_claims WHERE turn=new.id; END`,
		`CREATE TRIGGER IF NOT EXISTS runtime_tool_claims_agent_delete AFTER DELETE ON agents BEGIN DELETE FROM runtime_tool_claims WHERE turn=old.id; END`,
	},
	// Retained allocations are never cleanup debts, even after their room goes away.
	149: {`CREATE TABLE IF NOT EXISTS retained_boxes (host TEXT NOT NULL REFERENCES hosts(name), registration INTEGER NOT NULL REFERENCES host_registrations(id), box TEXT NOT NULL, room TEXT NOT NULL, session TEXT NOT NULL, slice TEXT NOT NULL, replacement TEXT NOT NULL, retired_at INTEGER NOT NULL, PRIMARY KEY(host, box))`},
	// The previous session timer belonged to the last failed turn. Recover its
	// original inputs and any acknowledged steers, never unrelated pending work.
	148: {
		// Only the last non-stopped result contributes to the failure view. Preserve
		// the old decision for parked, cancelled and already running retries.
		`CREATE TABLE IF NOT EXISTS deferred_model_turns (turn TEXT PRIMARY KEY REFERENCES turns(id))`,
		`INSERT OR IGNORE INTO deferred_model_turns(turn)
 SELECT t.id FROM sessions s JOIN turns t ON t.id=(SELECT id FROM turns WHERE session=s.id AND ended_at IS NOT NULL AND outcome!='stopped' ORDER BY ended_at DESC,rowid DESC LIMIT 1)
 WHERE t.outcome='failed' AND (s.model_retry_at!=0 OR ` + modelRetrying + `)`,
		`CREATE TABLE IF NOT EXISTS model_retry_inputs (session TEXT NOT NULL REFERENCES sessions(id), seq INTEGER NOT NULL, due INTEGER NOT NULL, attempts INTEGER NOT NULL, agy INTEGER NOT NULL, PRIMARY KEY(session, seq))`,
		`INSERT OR IGNORE INTO model_retry_inputs(session,seq,due,attempts,agy)
 SELECT s.id,d.seq,s.model_retry_at,s.model_retries,coalesce(nullif(t.harness,''),(SELECT harness FROM boxes WHERE session=s.id),'')='agy' FROM sessions s
 JOIN turns t ON t.id=(SELECT id FROM turns WHERE session=s.id ORDER BY started_seq DESC LIMIT 1)
 JOIN events e ON e.seq=t.started_seq
 JOIN deliveries d ON d.to_kind='session' AND d.to_id=s.id AND d.state='pending' AND d.state IN ('pending','taken')
 WHERE s.model_retry_at>0 AND t.outcome='failed' AND (
   EXISTS (SELECT 1 FROM json_each(CAST(e.body AS TEXT),'$.inputs') i JOIN events input ON input.id=i.value WHERE input.seq=d.seq)
   OR (d.seq>t.started_seq AND EXISTS (SELECT 1 FROM conversation_receipts WHERE session=s.id AND seq=d.seq)))`,
	},
	// Antigravity moves out of boxes once, for good, behind a verification on every registration of every host the
	// installation ever had. The ledger opens a registration when a host is added or its SSH target changes from one machine
	// to another, closes it on removal or that change, and never removes one; a store upgraded to it says its history before
	// is unknown.
	147: {
		`CREATE TABLE IF NOT EXISTS agy_cutover (one INTEGER PRIMARY KEY CHECK (one=1), id TEXT NOT NULL, state TEXT NOT NULL, started_at INTEGER NOT NULL, verified_at INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS agy_cutover_hosts (cutover TEXT NOT NULL, registration INTEGER NOT NULL, host TEXT NOT NULL, verified INTEGER NOT NULL, detail TEXT NOT NULL, at INTEGER NOT NULL, PRIMARY KEY(cutover, registration))`,
		`CREATE TABLE IF NOT EXISTS host_registrations (id INTEGER PRIMARY KEY AUTOINCREMENT, host TEXT NOT NULL, ssh TEXT NOT NULL, origin TEXT NOT NULL, closed_at INTEGER NOT NULL DEFAULT 0)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS host_registrations_open ON host_registrations(host) WHERE closed_at=0`,
		`CREATE TRIGGER IF NOT EXISTS host_registration_add AFTER INSERT ON hosts BEGIN INSERT INTO host_registrations(host,ssh,origin) VALUES(new.name,new.ssh,'live'); END`,
		`CREATE TRIGGER IF NOT EXISTS host_registration_remove AFTER DELETE ON hosts BEGIN UPDATE host_registrations SET closed_at=max(1,CAST(unixepoch('subsec')*1000 AS INTEGER)) WHERE host=old.name AND closed_at=0; END`,
		`CREATE TRIGGER IF NOT EXISTS host_registration_move AFTER UPDATE OF ssh ON hosts WHEN old.ssh!='' AND new.ssh!=old.ssh BEGIN UPDATE host_registrations SET closed_at=max(1,CAST(unixepoch('subsec')*1000 AS INTEGER)) WHERE host=old.name AND closed_at=0; INSERT INTO host_registrations(host,ssh,origin) VALUES(new.name,new.ssh,'live'); END`,
		`CREATE TRIGGER IF NOT EXISTS host_registration_provisioned AFTER UPDATE OF ssh ON hosts WHEN old.ssh='' AND new.ssh!='' BEGIN UPDATE host_registrations SET ssh=new.ssh WHERE host=new.name AND closed_at=0; END`,
		`INSERT INTO host_registrations(host,ssh,origin) SELECT name,ssh,'seeded' FROM hosts h WHERE NOT EXISTS (SELECT 1 FROM host_registrations r WHERE r.host=h.name AND r.closed_at=0) ORDER BY name`,
		`INSERT OR IGNORE INTO meta(key,value) VALUES('host_ledger','partial')`,
	},
	// Attempted native workers, retained until the host confirms their retirement.
	146: {`CREATE TABLE IF NOT EXISTS runtime_workers (session TEXT NOT NULL, agent TEXT NOT NULL, generation TEXT NOT NULL, provider TEXT NOT NULL, account TEXT NOT NULL, activation INTEGER NOT NULL, PRIMARY KEY(session, agent, generation))`},
	// A provider the owner activates an account for serves with that one account everywhere; one sequence numbers its activations.
	145: {
		`CREATE TABLE IF NOT EXISTS provider_activations (provider TEXT PRIMARY KEY, account TEXT NOT NULL, generation INTEGER NOT NULL, state TEXT NOT NULL, target TEXT NOT NULL, attempt INTEGER NOT NULL, live_account TEXT NOT NULL, live_generation INTEGER NOT NULL, detail TEXT NOT NULL, updated_at INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS provider_activation_seq (one INTEGER PRIMARY KEY CHECK (one=1), generation INTEGER NOT NULL, revision INTEGER NOT NULL)`,
	},
	// Outstanding private summary request or the context still owed to its successor.
	144: {
		`CREATE INDEX IF NOT EXISTS events_session_clear ON events(json_extract(CAST(body AS TEXT),'$.session'), seq) WHERE type='session.cleared'`,
		`CREATE TABLE IF NOT EXISTS turn_conversations (turn TEXT PRIMARY KEY REFERENCES turns(id), generation TEXT NOT NULL, workspace TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS session_handoffs (session TEXT PRIMARY KEY REFERENCES sessions(id), generation TEXT NOT NULL, request TEXT NOT NULL, target BLOB NOT NULL, expires INTEGER NOT NULL, summary TEXT, carrier TEXT NOT NULL DEFAULT '')`,
	},
	// Independent conversations for the advisor and each workflow agent.
	143: {
		`CREATE TABLE IF NOT EXISTS agent_grants (agent TEXT PRIMARY KEY REFERENCES agents(id) ON DELETE CASCADE, dir TEXT NOT NULL, read_only INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS agent_conversations (session TEXT NOT NULL REFERENCES sessions(id), name TEXT NOT NULL, agent TEXT NOT NULL, generation TEXT NOT NULL, binding BLOB NOT NULL, workspace TEXT NOT NULL, provider TEXT NOT NULL, PRIMARY KEY(session, name))`,
		`CREATE INDEX IF NOT EXISTS agent_conversations_agent ON agent_conversations(agent)`,
	},
	// The session owns the current native conversation, independently of a box restart.
	142: {
		`CREATE TABLE IF NOT EXISTS box_workspaces (box TEXT PRIMARY KEY REFERENCES boxes(id), generation TEXT NOT NULL, conversations INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS conversation_receipts (session TEXT NOT NULL REFERENCES sessions(id), seq INTEGER NOT NULL, generation TEXT NOT NULL, PRIMARY KEY(session, seq))`,
		`CREATE TABLE IF NOT EXISTS session_conversations (session TEXT PRIMARY KEY REFERENCES sessions(id), turn TEXT NOT NULL, generation TEXT NOT NULL, binding BLOB NOT NULL, recovery TEXT NOT NULL, workspace TEXT NOT NULL)`,
	},
	// A workflows v2 steer delivered to a running node stays with the node until it ends, so a box restart can give it again.
	141: {`CREATE TABLE IF NOT EXISTS wf_node_steers (id INTEGER PRIMARY KEY AUTOINCREMENT, run TEXT NOT NULL REFERENCES wf_runs(id), node TEXT NOT NULL, text TEXT NOT NULL, created_at INTEGER NOT NULL)`, `CREATE INDEX IF NOT EXISTS wf_node_steers_node ON wf_node_steers(run, node)`},
	// A subscription can feed a workflows v2 inbox.
	140: {`CREATE TABLE IF NOT EXISTS wf_inbox_subscriptions (sub TEXT PRIMARY KEY REFERENCES subscriptions(id) ON DELETE CASCADE, name TEXT NOT NULL, key TEXT NOT NULL, latest INTEGER NOT NULL, include_own INTEGER NOT NULL)`},
	// Workflows v2: runs in their owner's box, their nodes and the inboxes of persistent runs; an agent may belong to a run and node, with no turn.
	139: {
		`CREATE TABLE IF NOT EXISTS wf_runs (id TEXT PRIMARY KEY, room TEXT NOT NULL REFERENCES rooms(id), session TEXT NOT NULL REFERENCES sessions(id), name TEXT NOT NULL, description TEXT NOT NULL, script TEXT NOT NULL, version INTEGER NOT NULL, args TEXT NOT NULL, profiles TEXT NOT NULL, inbox INTEGER NOT NULL, state TEXT NOT NULL, status TEXT NOT NULL DEFAULT '', status_at INTEGER NOT NULL DEFAULT 0, result TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '', input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0, cache_read_tokens INTEGER NOT NULL DEFAULT 0, cache_write_tokens INTEGER NOT NULL DEFAULT 0, client_id TEXT NOT NULL DEFAULT '', started_at INTEGER NOT NULL, ended_at INTEGER NOT NULL DEFAULT 0)`,
		`CREATE INDEX IF NOT EXISTS wf_runs_room ON wf_runs(room, started_at)`,
		`CREATE INDEX IF NOT EXISTS wf_runs_session ON wf_runs(session, state)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS wf_runs_inbox ON wf_runs(room, name) WHERE inbox=1 AND state IN ('running','idle')`,
		`CREATE UNIQUE INDEX IF NOT EXISTS wf_runs_client ON wf_runs(session, client_id) WHERE client_id!=''`,
		`CREATE TABLE IF NOT EXISTS wf_nodes (run TEXT NOT NULL REFERENCES wf_runs(id), key TEXT NOT NULL, seq INTEGER NOT NULL, kind TEXT NOT NULL, label TEXT NOT NULL, phase TEXT NOT NULL, lane TEXT NOT NULL, item TEXT NOT NULL, name TEXT NOT NULL, profile TEXT NOT NULL, detail TEXT NOT NULL, state TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '', result TEXT NOT NULL DEFAULT '', raw_text TEXT NOT NULL DEFAULT '', agent TEXT NOT NULL DEFAULT '', branch TEXT NOT NULL DEFAULT '', commit_sha TEXT NOT NULL DEFAULT '', tool_calls INTEGER NOT NULL DEFAULT 0, last_activity INTEGER NOT NULL DEFAULT 0, progress_offset INTEGER NOT NULL DEFAULT 0, model TEXT NOT NULL DEFAULT '', input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0, cache_read_tokens INTEGER NOT NULL DEFAULT 0, cache_write_tokens INTEGER NOT NULL DEFAULT 0, started_at INTEGER NOT NULL, ended_at INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(run, key))`,
		`CREATE TABLE IF NOT EXISTS wf_inbox (id TEXT PRIMARY KEY, room TEXT NOT NULL REFERENCES rooms(id), name TEXT NOT NULL, key TEXT NOT NULL, from_kind TEXT NOT NULL, from_id TEXT NOT NULL, sub TEXT NOT NULL, text TEXT NOT NULL, data TEXT NOT NULL, event TEXT NOT NULL, state TEXT NOT NULL, run TEXT NOT NULL DEFAULT '', stage TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, taken_at INTEGER NOT NULL DEFAULT 0, ended_at INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE IF NOT EXISTS wf_steers (id INTEGER PRIMARY KEY AUTOINCREMENT, run TEXT NOT NULL REFERENCES wf_runs(id), name TEXT NOT NULL, text TEXT NOT NULL, created_at INTEGER NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS wf_inbox_name ON wf_inbox(room, name, state)`,
		`CREATE INDEX IF NOT EXISTS wf_inbox_run ON wf_inbox(run, state)`,
		`ALTER TABLE agents ADD COLUMN run TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE agents ADD COLUMN node TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS agents_run ON agents(run) WHERE run!=''`,
	},
	// An account whose sign-in renewal was refused alerts roots once, until it serves again; account_alerts was never used.
	137: {`DROP TABLE IF EXISTS account_alerts`, `CREATE TABLE IF NOT EXISTS signin_warnings (account TEXT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE)`},
	// A channel mapping may accept other bots' messages.
	138: {`ALTER TABLE discord_routes ADD COLUMN bots INTEGER NOT NULL DEFAULT 0`},
	// agy: when an account's usage limit resets, from the stated reset of a turn that ended on it. Sessions of an agy account take no turn before then.
	134: {`CREATE TABLE IF NOT EXISTS agy_limits (account TEXT PRIMARY KEY, until INTEGER NOT NULL)`},
	135: {`CREATE TABLE IF NOT EXISTS agy_accounts (id TEXT PRIMARY KEY, label TEXT NOT NULL, created INTEGER NOT NULL)`},
	// agy: which added account is active for every agy session, whose sign-in the engine host's token file holds, and an unfinished switch (held, its target and the host it stopped at). One row.
	136: {`CREATE TABLE IF NOT EXISTS agy_account (one INTEGER PRIMARY KEY CHECK (one=1), active TEXT NOT NULL DEFAULT '', held INTEGER NOT NULL DEFAULT 0, target TEXT NOT NULL DEFAULT '', stuck_host TEXT NOT NULL DEFAULT '')`},
	133: {`ALTER TABLE room_repos ADD COLUMN step_branch_expiry INTEGER NOT NULL DEFAULT 0`},
	// A GitHub poll may outlive deletion and re-creation of a repository registration.
	131: {`CREATE TABLE IF NOT EXISTS repo_registrations (repo TEXT PRIMARY KEY REFERENCES repos(repo) ON DELETE CASCADE, generation TEXT NOT NULL)`, `INSERT INTO repo_registrations(repo,generation) SELECT repo,lower(hex(randomblob(16))) FROM repos WHERE true ON CONFLICT(repo) DO NOTHING`},
	// agy on any host that has it: a host reports whether agy is installed and signed in there, and a box of an agy session waits for such a host.
	132: {
		`ALTER TABLE hosts ADD COLUMN agy INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE boxes ADD COLUMN agy INTEGER NOT NULL DEFAULT 0`,
	},
	// agy: the events seq from which a session's fresh conversation needs a handoff (it changed harness), what its box said at its last
	// hello (the handoff generation its container was made for, the harness it was told, and whether it can hand a conversation over),
	// and the harness of the box each turn was dispatched on, which is the one that serves it.
	130: {
		`ALTER TABLE sessions ADD COLUMN handoff INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE boxes ADD COLUMN launch_gen INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE boxes ADD COLUMN harness TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE boxes ADD COLUMN can_handoff INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE turns ADD COLUMN harness TEXT NOT NULL DEFAULT ''`,
	},
	// Session conversation clearing: pending clear timestamp on sessions, and the turn that consumed it.
	129: {
		`ALTER TABLE sessions ADD COLUMN cleared_at INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE turns ADD COLUMN cleared_at INTEGER NOT NULL DEFAULT 0`,
	},
	// Feed services (spec 5.18): message dedupe, outbound queue and counters on services.
	128: {
		`ALTER TABLE services ADD COLUMN feed_in INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE services ADD COLUMN feed_out INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE services ADD COLUMN feed_last_at INTEGER NOT NULL DEFAULT 0`,
		`CREATE TABLE service_feed_messages (service TEXT NOT NULL REFERENCES services(id), id TEXT NOT NULL, at INTEGER NOT NULL, PRIMARY KEY(service, id))`,
		`CREATE TABLE service_outbox (id TEXT PRIMARY KEY, service TEXT NOT NULL REFERENCES services(id), room TEXT NOT NULL REFERENCES rooms(id), recipient TEXT NOT NULL, text TEXT NOT NULL, created_at INTEGER NOT NULL, acked_at INTEGER NOT NULL DEFAULT 0)`,
		`CREATE INDEX service_outbox_pending ON service_outbox(service, created_at) WHERE acked_at = 0`,
	},
	127: {
		`DROP TABLE IF EXISTS browser_leases`,
		`ALTER TABLE browsers DROP COLUMN generation`,
	},
	126: {
		`CREATE TABLE browsers (name TEXT PRIMARY KEY, generation INTEGER NOT NULL DEFAULT 1)`,
		`CREATE TABLE browser_leases (profile TEXT PRIMARY KEY REFERENCES browsers(name) ON DELETE CASCADE, box TEXT NOT NULL, session TEXT NOT NULL, generation INTEGER NOT NULL, since INTEGER NOT NULL)`,
		`ALTER TABLE rooms ADD COLUMN browser TEXT NOT NULL DEFAULT ''`,
	},
	125: {`ALTER TABLE workflow_steps ADD COLUMN raw_text TEXT NOT NULL DEFAULT ''`},
	124: {`ALTER TABLE room_repos ADD COLUMN ci_hosts TEXT NOT NULL DEFAULT '[]'`},
	// A subscription's workflow is a service: one run that serves the queue. Its rows are claimed by the run's box start and
	// handed over again after a lost box, so an old claim, and the per-event runs of the last release, are released.
	123: {`ALTER TABLE workflow_runs ADD COLUMN served TEXT NOT NULL DEFAULT ''`, `ALTER TABLE workflow_steps ADD COLUMN event INTEGER NOT NULL DEFAULT 0`, `ALTER TABLE workflow_queue ADD COLUMN boot TEXT NOT NULL DEFAULT ''`, `ALTER TABLE workflow_queue ADD COLUMN handovers INTEGER NOT NULL DEFAULT 0`, `UPDATE workflow_queue SET run=''`, `CREATE UNIQUE INDEX workflow_runs_service ON workflow_runs(sub) WHERE sub!='' AND key='' AND state='running'`, `CREATE INDEX workflow_queue_key ON workflow_queue(sub,key,id)`, `CREATE TABLE workflow_streaks (sub TEXT NOT NULL REFERENCES subscriptions(id) ON DELETE CASCADE, key TEXT NOT NULL, PRIMARY KEY(sub,key))`},
	// Complete transcript records contribute once to a running workflow step's persisted totals.
	122: {`ALTER TABLE workflow_steps ADD COLUMN progress_offset INTEGER NOT NULL DEFAULT 0`, `ALTER TABLE workflow_steps ADD COLUMN tool_calls INTEGER NOT NULL DEFAULT 0`, `ALTER TABLE workflow_steps ADD COLUMN last_activity INTEGER NOT NULL DEFAULT 0`},
	// The advisor is an agent in root's box, not a session: each open advisor session starts closing with its box to close, and the flag goes.
	121: {`UPDATE sessions SET state='closing',close_reason='the advisor is an agent in root''s box now' WHERE advisor=1 AND closed_at IS NULL AND state='open'`, `UPDATE boxes SET want='close',due_at=0 WHERE session IN (SELECT id FROM sessions WHERE advisor=1 AND state='closing' AND closed_at IS NULL)`, `ALTER TABLE sessions DROP COLUMN advisor`},
	// The room's advisor setting is a profile on the room, not a session; each open advisor session's profile becomes it. An agent is one turn of an in-box agent.
	120: {`ALTER TABLE rooms ADD COLUMN advisor_profile TEXT NOT NULL DEFAULT ''`, `UPDATE rooms SET advisor_profile=COALESCE((SELECT profile FROM sessions WHERE room=rooms.id AND advisor=1 AND closed_at IS NULL AND state='open'),'')`, agentsTable},
	// A room's gitSigning switch: its boxes sign commits and tags with the engine's key when it is on.
	119: {`ALTER TABLE rooms ADD COLUMN git_signing INTEGER NOT NULL DEFAULT 0`},
	118: {`ALTER TABLE sessions ADD COLUMN advisor INTEGER NOT NULL DEFAULT 0`},
	117: {`CREATE TABLE IF NOT EXISTS discord_dm_routes (channel TEXT PRIMARY KEY, guild TEXT NOT NULL, room TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE)`},
	116: {`ALTER TABLE workflow_runs ADD COLUMN released_steps TEXT NOT NULL DEFAULT '[]'`},
	114: {`ALTER TABLE workflow_runs RENAME COLUMN subject TO key`, `ALTER TABLE workflow_queue RENAME COLUMN subject TO key`, `ALTER TABLE workflow_state RENAME COLUMN subject TO key`, `ALTER TABLE workflow_subscriptions RENAME COLUMN subject_key TO key`, `ALTER TABLE workflow_subscriptions RENAME COLUMN once_only TO latest`, `ALTER TABLE workflow_subscriptions RENAME COLUMN report TO parent`},
	115: {`ALTER TABLE workflow_runs ADD COLUMN paused_steps TEXT NOT NULL DEFAULT '[]'`},
	111: {`ALTER TABLE workflow_runs ADD COLUMN paused INTEGER NOT NULL DEFAULT 0`},
	112: {`ALTER TABLE workflow_runs ADD COLUMN sub TEXT NOT NULL DEFAULT ''`, `ALTER TABLE workflow_runs ADD COLUMN subject TEXT NOT NULL DEFAULT ''`, `CREATE TABLE IF NOT EXISTS workflow_subscriptions (sub TEXT PRIMARY KEY REFERENCES subscriptions(id) ON DELETE CASCADE, script TEXT NOT NULL, args TEXT NOT NULL, subject_key TEXT NOT NULL, once_only INTEGER NOT NULL, report TEXT NOT NULL, include_own INTEGER NOT NULL)`, `CREATE TABLE IF NOT EXISTS workflow_queue (id INTEGER PRIMARY KEY AUTOINCREMENT, sub TEXT NOT NULL REFERENCES subscriptions(id) ON DELETE CASCADE, subject TEXT NOT NULL, seq INTEGER NOT NULL, body TEXT NOT NULL, run TEXT NOT NULL DEFAULT '')`, `CREATE TABLE IF NOT EXISTS workflow_state (sub TEXT NOT NULL REFERENCES subscriptions(id) ON DELETE CASCADE, subject TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY(sub,subject))`},
	113: {`ALTER TABLE room_repos ADD COLUMN pr_events INTEGER NOT NULL DEFAULT 0`, `ALTER TABLE room_repos ADD COLUMN pr_census_at INTEGER NOT NULL DEFAULT 0`, `CREATE TABLE IF NOT EXISTS room_pr_observed (room TEXT NOT NULL, repo TEXT NOT NULL, number INTEGER NOT NULL, snapshot TEXT NOT NULL, PRIMARY KEY(room,repo,number), FOREIGN KEY(room,repo) REFERENCES room_repos(room,repo) ON DELETE CASCADE);`},
	110: {`CREATE TABLE IF NOT EXISTS discord_owned (room TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE, guild TEXT NOT NULL, kind TEXT NOT NULL, path TEXT NOT NULL, id TEXT NOT NULL, channel TEXT NOT NULL DEFAULT '', content TEXT NOT NULL DEFAULT '', PRIMARY KEY(room,guild,kind,path))`},
	109: {`CREATE TEMP TABLE discord_routes_old AS SELECT guild,channel,room,session,instructions FROM discord_routes`, `DROP TABLE discord_routes`, `CREATE TABLE discord_routes (guild TEXT NOT NULL, channel TEXT NOT NULL, room TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE, session TEXT NOT NULL, instructions TEXT NOT NULL DEFAULT '', policy TEXT NOT NULL DEFAULT '', policy_resolved TEXT NOT NULL DEFAULT '', PRIMARY KEY(guild,channel))`, `INSERT INTO discord_routes(guild,channel,room,session,instructions) SELECT guild,channel,room,session,instructions FROM discord_routes_old`, `DROP TABLE discord_routes_old`},
	// The rooms that prefer an account, each one it serves.
	108: {`CREATE TABLE IF NOT EXISTS account_prefs (account TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE, room TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE, PRIMARY KEY(account, room))`},
	107: {`CREATE INDEX IF NOT EXISTS deliveries_by_turn ON deliveries(to_kind,to_id,turn,seq)`},
	106: {`CREATE TABLE IF NOT EXISTS discord_messages (message TEXT PRIMARY KEY, room TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE)`, `CREATE TABLE IF NOT EXISTS discord_routes (guild TEXT NOT NULL, channel TEXT NOT NULL, room TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE, session TEXT NOT NULL, instructions TEXT NOT NULL DEFAULT '', PRIMARY KEY(guild,channel))`, `CREATE TABLE IF NOT EXISTS discord_outbox (id INTEGER PRIMARY KEY, room TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE, session TEXT NOT NULL, channel TEXT NOT NULL, message TEXT NOT NULL, text TEXT NOT NULL, group_key TEXT NOT NULL DEFAULT '', attempts INTEGER NOT NULL DEFAULT 0, due_at INTEGER NOT NULL DEFAULT 0)`, `CREATE INDEX IF NOT EXISTS discord_outbox_group ON discord_outbox(group_key,id)`},
	// The replies a session still owes after a turn that ended while it waited for a job or a child (spec 7.1).
	105: {`CREATE TABLE IF NOT EXISTS replies_owed (session TEXT PRIMARY KEY REFERENCES sessions(id), replies TEXT NOT NULL)`},
	104: {`CREATE TABLE IF NOT EXISTS room_github_accounts (room TEXT PRIMARY KEY REFERENCES rooms(id) ON DELETE CASCADE, login TEXT NOT NULL, name TEXT NOT NULL, email TEXT NOT NULL, credential TEXT NOT NULL)`},
	// A session holds one goal, with a todo list two levels deep. A holder of several keeps its own (the goal it was started
	// with) or else its oldest. Each other one with no open item ends done; one with open items becomes an item of the kept
	// goal, its open items that item's subtasks. Numbers are fixed in temp tables before any insert.
	103: {
		`ALTER TABLE goal_items ADD COLUMN parent INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE goals ADD COLUMN folded_goal INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE goals ADD COLUMN folded_item INTEGER NOT NULL DEFAULT 0`,
		`CREATE TEMP TABLE one_goal_keep AS SELECT g.room,g.session,COALESCE((SELECT k.number FROM goals k JOIN sessions s ON s.id=k.session WHERE k.room=g.room AND k.session=g.session AND k.state='active' AND k.text=s.goal AND k.created_at=s.created_at ORDER BY k.number LIMIT 1),MIN(g.number)) AS keeper FROM goals g WHERE g.state='active' AND g.session IS NOT NULL GROUP BY g.room,g.session HAVING COUNT(*)>1`,
		`CREATE TEMP TABLE one_goal_extra AS SELECT g.room,g.number AS goal,k.keeper,g.text,g.done_when,(SELECT COUNT(*) FROM goal_items i WHERE i.room=g.room AND i.goal=g.number AND i.state='open') AS open FROM goals g JOIN one_goal_keep k ON k.room=g.room AND k.session=g.session WHERE g.state='active' AND g.number<>k.keeper`,
		`CREATE TEMP TABLE one_goal_fold AS SELECT e.room,e.goal,e.keeper,e.text,e.done_when,(SELECT COALESCE(MAX(i.number),0) FROM goal_items i WHERE i.room=e.room AND i.goal=e.keeper)+ROW_NUMBER() OVER (PARTITION BY e.room,e.keeper ORDER BY e.goal) AS header FROM one_goal_extra e WHERE e.open>0`,
		`CREATE TEMP TABLE one_goal_copy AS SELECT f.room,f.keeper,f.header,i.text,(SELECT MAX(x.header) FROM one_goal_fold x WHERE x.room=f.room AND x.keeper=f.keeper)+ROW_NUMBER() OVER (PARTITION BY f.room,f.keeper ORDER BY f.goal,i.number) AS number FROM one_goal_fold f JOIN goal_items i ON i.room=f.room AND i.goal=f.goal AND i.state='open'`,
		`INSERT INTO goal_items(room,goal,number,parent,text,state,created_at,updated_at) SELECT room,keeper,header,0,'from g'||goal||': '||text||CASE WHEN done_when<>'' THEN ' — done when: '||done_when ELSE '' END,'open',(CAST(strftime('%s','now') AS INTEGER)*1000),(CAST(strftime('%s','now') AS INTEGER)*1000) FROM one_goal_fold`,
		`INSERT INTO goal_items(room,goal,number,parent,text,state,created_at,updated_at) SELECT room,keeper,number,header,text,'open',(CAST(strftime('%s','now') AS INTEGER)*1000),(CAST(strftime('%s','now') AS INTEGER)*1000) FROM one_goal_copy`,
		`UPDATE goals SET state='dropped',folded_goal=(SELECT f.keeper FROM one_goal_fold f WHERE f.room=goals.room AND f.goal=goals.number),folded_item=(SELECT f.header FROM one_goal_fold f WHERE f.room=goals.room AND f.goal=goals.number),summary='folded into g'||(SELECT f.keeper FROM one_goal_fold f WHERE f.room=goals.room AND f.goal=goals.number)||' as item '||(SELECT f.header FROM one_goal_fold f WHERE f.room=goals.room AND f.goal=goals.number)||' when a session came to hold one goal',updated_at=(CAST(strftime('%s','now') AS INTEGER)*1000) WHERE EXISTS (SELECT 1 FROM one_goal_fold f WHERE f.room=goals.room AND f.goal=goals.number)`,
		`UPDATE goals SET state='done',summary='ended when a session came to hold one goal',updated_at=(CAST(strftime('%s','now') AS INTEGER)*1000) WHERE EXISTS (SELECT 1 FROM one_goal_extra e WHERE e.room=goals.room AND e.goal=goals.number AND e.open=0)`,
		`DROP TABLE one_goal_copy`, `DROP TABLE one_goal_fold`, `DROP TABLE one_goal_extra`, `DROP TABLE one_goal_keep`,
		`DROP INDEX goals_holder`,
		`CREATE UNIQUE INDEX goals_holder ON goals(session) WHERE state='active'`,
	},
	102: {`UPDATE turns SET ended_at=(SELECT closed_at FROM sessions WHERE id=turns.session),outcome='closed' WHERE ended_at IS NULL AND session IN (SELECT id FROM sessions WHERE state='closed' AND closed_at IS NOT NULL)`},
	// SQLite needs this exact IN predicate in callers; state='pending' alone
	// does not prove that a query can use this partial index.
	100: {`CREATE INDEX deliveries_open ON deliveries(to_kind,to_id,seq) WHERE state IN ('pending','taken')`},
	101: {`ALTER TABLE deliveries ADD COLUMN taken_at INTEGER NOT NULL DEFAULT 0`, `ALTER TABLE turns ADD COLUMN model_sent_at INTEGER NOT NULL DEFAULT 0`},
	// Work already queued before batching was introduced keeps its existing timing.
	99: {`ALTER TABLE deliveries ADD COLUMN immediate INTEGER NOT NULL DEFAULT 0`, `UPDATE deliveries SET immediate=1 WHERE state IN ('pending','taken')`},
	98: {`ALTER TABLE pr_owners ADD COLUMN stack INTEGER`, `ALTER TABLE pr_owners ADD COLUMN position INTEGER`, `CREATE TABLE pr_stack_layers (repo TEXT NOT NULL COLLATE NOCASE, number INTEGER NOT NULL, stack INTEGER NOT NULL, position INTEGER NOT NULL, size INTEGER NOT NULL, PRIMARY KEY(repo, number))`},
	97: {`ALTER TABLE hosts ADD COLUMN ci_scale INTEGER NOT NULL DEFAULT 1 CHECK(ci_scale BETWEEN 1 AND 4)`},
	// A nonempty original host consumes one safe other-host create retry, including across restarts.
	96: {`ALTER TABLE boxes ADD COLUMN create_retry_host TEXT NOT NULL DEFAULT ''`},
	// shell.job.ended lost exitCode: End says how a job ended. Bodies decode strictly, and they stay BLOBs.
	73: {`UPDATE events SET body=CAST(json_remove(CAST(body AS TEXT),'$.exitCode') AS BLOB) WHERE type='shell.job.ended' AND json_type(CAST(body AS TEXT),'$.exitCode') IS NOT NULL`},
	// A resumed run owns the branches of the run it resumes, so a run keeps which run that is.
	74: {`ALTER TABLE workflow_runs ADD COLUMN resumes TEXT NOT NULL DEFAULT ''`},
	// A reload gives a running run a new script, so a run keeps each version and a step records the one that started it. A
	// step a resumed run kept started before the run did, in another run, and has none.
	75: {
		`ALTER TABLE workflow_runs ADD COLUMN version INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE workflow_steps ADD COLUMN version INTEGER NOT NULL DEFAULT 0`,
		`CREATE TABLE workflow_scripts (run TEXT NOT NULL REFERENCES workflow_runs(id), version INTEGER NOT NULL, script TEXT NOT NULL, created_at INTEGER NOT NULL, PRIMARY KEY(run, version))`,
		`INSERT INTO workflow_scripts(run,version,script,created_at) SELECT id,1,script,started_at FROM workflow_runs`,
		`UPDATE workflow_steps SET version=1 WHERE started_at>=(SELECT started_at FROM workflow_runs WHERE id=workflow_steps.run)`,
	},
	// A script's status() lines stay on its run, and a step names the subject it is about.
	76: {`ALTER TABLE workflow_runs ADD COLUMN status_lines TEXT NOT NULL DEFAULT '[]'`, `ALTER TABLE workflow_steps ADD COLUMN lane TEXT NOT NULL DEFAULT ''`},
	// A post to a parent that can't receive goes up to the nearest ancestor that can, and keeps whom it was for and why. Close no
	// longer hands inputs over, so no row names a handoff.
	77: {`ALTER TABLE deliveries RENAME COLUMN handoff_from TO meant_for`, `ALTER TABLE deliveries ADD COLUMN meant_why TEXT NOT NULL DEFAULT ''`},
	// A host has two switches: agents for session boxes and ci for CI runners. A host that a repository already runs CI on
	// keeps it, and every host keeps its agents.
	78: {
		`ALTER TABLE hosts ADD COLUMN agents INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE hosts ADD COLUMN ci INTEGER NOT NULL DEFAULT 0`,
		`UPDATE hosts SET ci=1 WHERE name IN (SELECT host FROM repo_ci_hosts)`,
	},
	// A workflow's runs-on picks a runner's size, and admission picks its host, so a repository's CI is on or off, with an
	// optional bound. A repository that named hosts is on, bounded by the runners it allowed them. A pool's node serves the
	// runners of the rooms that name its pool, as it serves their boxes.
	79: {
		`ALTER TABLE repos ADD COLUMN ci INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE repos ADD COLUMN ci_max INTEGER NOT NULL DEFAULT 0`,
		`UPDATE repos SET ci=1, ci_max=(SELECT SUM(runners) FROM repo_ci_hosts WHERE repo=repos.repo) WHERE repo IN (SELECT repo FROM repo_ci_hosts)`,
		`DROP TABLE repo_ci_hosts`,
		`UPDATE hosts SET ci=1 WHERE pool!=''`,
	},
	// A room's root may decide its sessions' host exec grant requests when the owner allows it; off until then.
	83: {`ALTER TABLE rooms ADD COLUMN root_approves_hostexec INTEGER NOT NULL DEFAULT 0`},
	// Backups are gone, so nothing records an off-host copy.
	80: {`DROP TABLE backup_copy_status`},
	82: {`ALTER TABLE hosts ADD COLUMN disk_total INTEGER NOT NULL DEFAULT 0`},
	// A host added exec only takes host-exec runs and nothing else, whatever its switches say.
	84: {`ALTER TABLE hosts ADD COLUMN exec_only INTEGER NOT NULL DEFAULT 0`},
	// The owner can say which host a paired device is on, so its inputs say where they come from.
	85: {`ALTER TABLE devices ADD COLUMN host TEXT NOT NULL DEFAULT ''`},
	// The owner-class operations a room's root may also decide are one set of kinds, which replaces the host exec flag. DROP COLUMN needs SQLite 3.35 or later.
	86: {
		`ALTER TABLE rooms ADD COLUMN root_approves TEXT NOT NULL DEFAULT '[]'`,
		`UPDATE rooms SET root_approves='["hostexec"]' WHERE root_approves_hostexec=1`,
		`ALTER TABLE rooms DROP COLUMN root_approves_hostexec`,
	},
	// A running turn records when it last used a tool, so a long turn that keeps working is not a stalled one.
	87: {`ALTER TABLE turns ADD COLUMN active_at INTEGER NOT NULL DEFAULT 0`},
	// Close keeps no archive (spec 5.9). A close that was held after failed archives, or was retrying its archive, is now a plain
	// close: the box is removed with nothing saved, and its retry state is cleared.
	88: {
		`UPDATE boxes SET want='close',state='closing',reason='',failures=0,due_at=0 WHERE want='hold'`,
		`UPDATE boxes SET reason='',failures=0,due_at=0 WHERE want='close' AND state='closing'`,
		`DROP TABLE IF EXISTS archives`,
	},
	// A session's branch is recorded, not derived from its ID. A session that has a repository keeps the branch it had.
	89: {
		`CREATE TABLE session_branches (repo TEXT NOT NULL, branch TEXT NOT NULL, session TEXT NOT NULL REFERENCES sessions(id), created_at INTEGER NOT NULL, PRIMARY KEY(repo, branch, session))`,
		`CREATE INDEX session_branches_session ON session_branches(session)`,
		`INSERT INTO session_branches(repo,branch,session,created_at) SELECT repo,'v2/'||id,id,created_at FROM sessions WHERE repo!=''`,
	},
	// A host reports its GPUs, and a box keeps the VRAM it asked of a card and the card it was given.
	90: {
		`ALTER TABLE hosts ADD COLUMN gpus TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE boxes ADD COLUMN gpu_gib INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE boxes ADD COLUMN gpu_index INTEGER NOT NULL DEFAULT 0`,
	},
	// The owner's workflow settings: one row for the global scope (room '') and one for each room that overrides it.
	91: {`CREATE TABLE workflow_settings (room TEXT PRIMARY KEY, settings TEXT NOT NULL)`},
	// A room's githubWrites setting (spec 7.9), JSON; `{}` is off.
	92: {`ALTER TABLE rooms ADD COLUMN github_writes TEXT NOT NULL DEFAULT '{}'`},
	// The default-branch head whose CI git.main_ci_finished has settled (spec 7.7). A head a store already holds starts settled, so enabling the event reports nothing from before it.
	93: {`ALTER TABLE repos ADD COLUMN ci_settled TEXT NOT NULL DEFAULT ''`, `UPDATE repos SET ci_settled=main_head`},
	// The recent default-branch heads of each repository and whether git.main_ci_finished has settled each (spec 7.7), in place of repos.ci_settled. A head a store already holds starts settled, so nothing from before the list is reported.
	94: {
		`CREATE TABLE repo_heads (repo TEXT NOT NULL REFERENCES repos(repo), seq INTEGER PRIMARY KEY AUTOINCREMENT, sha TEXT NOT NULL, seen_at INTEGER NOT NULL, settled INTEGER NOT NULL DEFAULT 0, UNIQUE(repo, sha))`,
		`INSERT INTO repo_heads(repo,sha,seen_at,settled) SELECT repo,main_head,0,1 FROM repos WHERE main_head<>''`,
		`ALTER TABLE repos DROP COLUMN ci_settled`,
	},
	// Services (spec 5.18): a long-running container on a host, its write-only secrets, and what a host that was offline still holds of a removed one.
	95: {
		`CREATE TABLE services (id TEXT PRIMARY KEY, room TEXT NOT NULL REFERENCES rooms(id), name TEXT NOT NULL, spec BLOB NOT NULL, generation INTEGER NOT NULL, host TEXT REFERENCES hosts(name), cpu_milli INTEGER NOT NULL, mem_bytes INTEGER NOT NULL, disk_bytes INTEGER NOT NULL, image_bytes INTEGER NOT NULL DEFAULT 0, image_estimate INTEGER NOT NULL DEFAULT 0, want TEXT NOT NULL, state TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '', cause TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL DEFAULT '', last_state TEXT NOT NULL DEFAULT '', deployed_generation INTEGER NOT NULL DEFAULT 0, image_ref TEXT NOT NULL DEFAULT '', previous_ref TEXT NOT NULL DEFAULT '', target_ref TEXT NOT NULL DEFAULT '', deployed_spec TEXT NOT NULL DEFAULT '', unit_sha TEXT NOT NULL DEFAULT '', restarts INTEGER NOT NULL DEFAULT 0, since INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL, placed_at INTEGER NOT NULL DEFAULT 0, rev INTEGER NOT NULL DEFAULT 0, by_kind TEXT NOT NULL, by_id TEXT NOT NULL)`,
		`CREATE UNIQUE INDEX services_room_name ON services(room, name) WHERE want != 'remove'`,
		`CREATE INDEX services_host ON services(host) WHERE host IS NOT NULL`,
		`CREATE TABLE service_secrets (service TEXT NOT NULL REFERENCES services(id), name TEXT NOT NULL, value BLOB NOT NULL, set_at INTEGER NOT NULL, PRIMARY KEY(service, name))`,
		`CREATE TABLE service_leftovers (host TEXT NOT NULL REFERENCES hosts(name), room TEXT NOT NULL, service TEXT NOT NULL, PRIMARY KEY(host, service))`,
		`CREATE TABLE service_image_sizes (room TEXT NOT NULL, source TEXT NOT NULL, bytes INTEGER NOT NULL, measured_at INTEGER NOT NULL, PRIMARY KEY(room, source))`,
	},
	81: {
		`ALTER TABLE hosts ADD COLUMN create_failures INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE hosts ADD COLUMN create_problem TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE hosts ADD COLUMN create_generation INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE boxes ADD COLUMN create_generation INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE boxes ADD COLUMN failed_create INTEGER NOT NULL DEFAULT 0`,
	},
}

// Check the schema before even a pre-migration runtime commit is allowed.
func supportedSchema(ctx context.Context, q sqlQuery, floor int, commit string) (int, error) {
	var value string
	if err := q.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = 'schema_version'").Scan(&value); err != nil {
		return 0, err
	}
	version, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("invalid schema version: %w", err)
	}
	if version < floor {
		return 0, &Error{Code: StoreTooOld, Message: fmt.Sprintf("This store is too old. Update through commit %s first.", commit)}
	}
	if version > schemaVersion {
		return 0, fmt.Errorf("unsupported schema version %d", version)
	}
	return version, nil
}

// upgrade applies each future numbered step in the same transaction as its version.
func upgrade(db *sql.DB, version int, steps map[int][]string) error {
	for ; version < schemaVersion; version++ {
		statements, ok := steps[version]
		if !ok {
			return fmt.Errorf("missing schema step %d to %d", version, version+1)
		}
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		for _, statement := range append(statements, fmt.Sprintf("UPDATE meta SET value='%d' WHERE key='schema_version'", version+1)) {
			if _, err := tx.Exec(statement); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

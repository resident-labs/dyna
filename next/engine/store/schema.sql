CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE connect_connector (id INTEGER PRIMARY KEY CHECK(id=1), missing INTEGER NOT NULL CHECK(missing IN (0,1)));
CREATE TABLE connect_attempt (id INTEGER PRIMARY KEY CHECK(id=1), state TEXT NOT NULL, expires INTEGER NOT NULL);
CREATE TABLE connect_link_state (id INTEGER PRIMARY KEY CHECK(id=1), epoch INTEGER NOT NULL CHECK(epoch>=0), linked INTEGER NOT NULL CHECK(linked IN (0,1)), generation INTEGER NOT NULL DEFAULT 0);
CREATE TABLE connect_nonces (nonce TEXT PRIMARY KEY, expires_at INTEGER NOT NULL);
CREATE TABLE rooms (id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, created_at INTEGER NOT NULL, cpus INTEGER NOT NULL, mem_bytes INTEGER NOT NULL, paused_at INTEGER, state TEXT NOT NULL DEFAULT 'open', reason TEXT NOT NULL DEFAULT '', only_hosts TEXT NOT NULL DEFAULT '[]', root_approves TEXT NOT NULL DEFAULT '[]', github_writes TEXT NOT NULL DEFAULT '{}', git_signing INTEGER NOT NULL DEFAULT 0, advisor_profile TEXT NOT NULL DEFAULT '', browser TEXT NOT NULL DEFAULT '');
CREATE TABLE room_github_accounts (room TEXT PRIMARY KEY REFERENCES rooms(id) ON DELETE CASCADE, login TEXT NOT NULL, name TEXT NOT NULL, email TEXT NOT NULL, credential TEXT NOT NULL);
CREATE TABLE repos (repo TEXT PRIMARY KEY, default_room TEXT NOT NULL REFERENCES rooms(id), main_head TEXT NOT NULL DEFAULT '', ci INTEGER NOT NULL DEFAULT 0, ci_max INTEGER NOT NULL DEFAULT 0);
CREATE TABLE repo_registrations (repo TEXT PRIMARY KEY REFERENCES repos(repo) ON DELETE CASCADE, generation TEXT NOT NULL);
CREATE TABLE repo_heads (repo TEXT NOT NULL REFERENCES repos(repo), seq INTEGER PRIMARY KEY AUTOINCREMENT, sha TEXT NOT NULL, seen_at INTEGER NOT NULL, settled INTEGER NOT NULL DEFAULT 0, UNIQUE(repo, sha));
CREATE TABLE room_repos (room TEXT NOT NULL REFERENCES rooms(id), repo TEXT NOT NULL REFERENCES repos(repo), is_default INTEGER NOT NULL, pr_events INTEGER NOT NULL DEFAULT 0, pr_census_at INTEGER NOT NULL DEFAULT 0, ci_hosts TEXT NOT NULL DEFAULT '[]', step_branch_expiry INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(room, repo));
CREATE UNIQUE INDEX room_repos_default ON room_repos(room) WHERE is_default = 1;
CREATE TABLE sessions (id TEXT PRIMARY KEY, room TEXT NOT NULL REFERENCES rooms(id), name TEXT NOT NULL, parent TEXT REFERENCES sessions(id), profile TEXT NOT NULL, state TEXT NOT NULL, goal TEXT NOT NULL, created_at INTEGER NOT NULL, closed_at INTEGER, repo TEXT NOT NULL DEFAULT '', shell_jobs INTEGER NOT NULL DEFAULT 0, model_retry_at INTEGER NOT NULL DEFAULT 0, model_retries INTEGER NOT NULL DEFAULT 0, close_reason TEXT NOT NULL DEFAULT '', compose TEXT NOT NULL DEFAULT '', cleared_at INTEGER NOT NULL DEFAULT 0, handoff INTEGER NOT NULL DEFAULT 0);
CREATE VIRTUAL TABLE session_search USING fts5(name);
CREATE TRIGGER session_search_insert AFTER INSERT ON sessions BEGIN INSERT INTO session_search(rowid,name) VALUES(new.rowid,new.name); END;
CREATE TRIGGER session_search_update AFTER UPDATE OF name ON sessions BEGIN UPDATE session_search SET name=new.name WHERE rowid=old.rowid; END;
CREATE TRIGGER session_search_delete AFTER DELETE ON sessions BEGIN DELETE FROM session_search WHERE rowid=old.rowid; END;
CREATE UNIQUE INDEX sessions_open_name ON sessions(room, name) WHERE closed_at IS NULL;
CREATE TABLE events (seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, at INTEGER NOT NULL, room TEXT REFERENCES rooms(id), type TEXT NOT NULL, from_kind TEXT NOT NULL, from_id TEXT NOT NULL, body BLOB NOT NULL, home TEXT, client_id TEXT);
CREATE VIRTUAL TABLE post_search USING fts5(text, author);
CREATE TRIGGER post_search_insert AFTER INSERT ON events WHEN new.type='post.created' BEGIN INSERT INTO post_search(rowid,text,author) VALUES(new.seq,coalesce(json_extract(CAST(new.body AS TEXT),'$.text'),''),CASE new.from_kind WHEN 'session' THEN coalesce((SELECT name FROM sessions WHERE id=new.from_id),'') ELSE new.from_kind END); END;
CREATE TRIGGER post_search_delete AFTER DELETE ON events WHEN old.type='post.created' BEGIN DELETE FROM post_search WHERE rowid=old.seq; END;
CREATE INDEX events_room_seq ON events(room, seq);
CREATE INDEX events_sender_type ON events(room, from_kind, from_id, type, seq);
CREATE UNIQUE INDEX events_client_id ON events(room, from_kind, from_id, client_id) WHERE client_id IS NOT NULL;
CREATE INDEX events_room_home ON events(room, home, seq) WHERE home IS NOT NULL;
CREATE INDEX events_session_clear ON events(json_extract(CAST(body AS TEXT),'$.session'), seq) WHERE type='session.cleared';
CREATE INDEX events_type_seq ON events(type, seq);
-- taken_at records each actual assignment to taken, for a new turn or steer; replay does not change it.
CREATE TABLE deliveries (to_kind TEXT NOT NULL, to_id TEXT NOT NULL, seq INTEGER NOT NULL REFERENCES events(seq), surface TEXT NOT NULL, reply_kind TEXT NOT NULL, reply_target_kind TEXT NOT NULL, reply_target_id TEXT NOT NULL, reply_home TEXT NOT NULL, reply_to TEXT NOT NULL, wake INTEGER NOT NULL, state TEXT NOT NULL, turn TEXT, queue TEXT, meant_for TEXT, meant_why TEXT NOT NULL DEFAULT '', immediate INTEGER NOT NULL DEFAULT 0, taken_at INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(to_kind, to_id, seq));
CREATE INDEX deliveries_by_turn ON deliveries(to_kind,to_id,turn,seq);
CREATE INDEX deliveries_open ON deliveries(to_kind,to_id,seq) WHERE state IN ('pending','taken');
-- model_sent_at: the first time the engine handed a model request for this turn to its model proxy.
-- A later rejection by the child proxy still counts; zero means not observed (including historical rows).
CREATE TABLE turns (id TEXT PRIMARY KEY, session TEXT NOT NULL REFERENCES sessions(id), started_at INTEGER NOT NULL, ended_at INTEGER, outcome TEXT NOT NULL, model TEXT NOT NULL, input_tokens INTEGER NOT NULL, output_tokens INTEGER NOT NULL, cache_read_tokens INTEGER NOT NULL, cache_write_tokens INTEGER NOT NULL, shell_jobs INTEGER NOT NULL DEFAULT -1, started_seq INTEGER, stop_requested_at INTEGER, sections BLOB, dispatched_model TEXT NOT NULL DEFAULT '', active_at INTEGER NOT NULL DEFAULT 0, model_sent_at INTEGER NOT NULL DEFAULT 0, cleared_at INTEGER NOT NULL DEFAULT 0, harness TEXT NOT NULL DEFAULT '');
CREATE TABLE hosts (name TEXT PRIMARY KEY, ssh TEXT NOT NULL, state TEXT NOT NULL, cpus INTEGER NOT NULL, mem_bytes INTEGER NOT NULL, disk_bytes INTEGER NOT NULL, checked_at INTEGER NOT NULL, maintained_at INTEGER NOT NULL DEFAULT 0, engine_host INTEGER, disk_floor INTEGER NOT NULL DEFAULT 21474836480, disk_low_since INTEGER NOT NULL DEFAULT 0, pool TEXT NOT NULL DEFAULT '', box TEXT NOT NULL DEFAULT '', agents INTEGER NOT NULL DEFAULT 1, ci INTEGER NOT NULL DEFAULT 0, create_failures INTEGER NOT NULL DEFAULT 0, create_problem TEXT NOT NULL DEFAULT '', create_generation INTEGER NOT NULL DEFAULT 0, disk_total INTEGER NOT NULL DEFAULT 0, exec_only INTEGER NOT NULL DEFAULT 0, gpus TEXT NOT NULL DEFAULT '[]', ci_scale INTEGER NOT NULL DEFAULT 1 CHECK(ci_scale BETWEEN 1 AND 4), agy INTEGER NOT NULL DEFAULT 0);
CREATE TABLE pools (name TEXT PRIMARY KEY, max INTEGER NOT NULL, per_session INTEGER NOT NULL, idle_ms INTEGER NOT NULL, failures INTEGER NOT NULL DEFAULT 0, retry_at INTEGER NOT NULL DEFAULT 0, problem TEXT NOT NULL DEFAULT '', told TEXT NOT NULL DEFAULT '[]');
CREATE TABLE disk_warnings (host TEXT PRIMARY KEY, at INTEGER NOT NULL);
CREATE TABLE room_shared (room TEXT PRIMARY KEY, bytes INTEGER NOT NULL, measured_at INTEGER NOT NULL);
CREATE TABLE host_rooms (host TEXT NOT NULL REFERENCES hosts(name), room TEXT NOT NULL REFERENCES rooms(id), PRIMARY KEY(host, room));
CREATE TABLE host_labels (host TEXT NOT NULL REFERENCES hosts(name), label TEXT NOT NULL, PRIMARY KEY(host, label));
CREATE TABLE boxes (id TEXT PRIMARY KEY, session TEXT NOT NULL UNIQUE REFERENCES sessions(id), host TEXT REFERENCES hosts(name), image TEXT NOT NULL, size TEXT NOT NULL, state TEXT NOT NULL, reason TEXT NOT NULL, slice TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, want TEXT NOT NULL DEFAULT 'run', due_at INTEGER NOT NULL DEFAULT 0, failures INTEGER NOT NULL DEFAULT 0, create_generation INTEGER NOT NULL DEFAULT 0, failed_create INTEGER NOT NULL DEFAULT 0, gpu_gib INTEGER NOT NULL DEFAULT 0, gpu_index INTEGER NOT NULL DEFAULT 0, create_retry_host TEXT NOT NULL DEFAULT '', launch_gen INTEGER NOT NULL DEFAULT 0, harness TEXT NOT NULL DEFAULT '', can_handoff INTEGER NOT NULL DEFAULT 0, agy INTEGER NOT NULL DEFAULT 0);
CREATE INDEX boxes_host_state ON boxes(host, state);
CREATE TABLE operations (id TEXT PRIMARY KEY, kind TEXT NOT NULL, room TEXT REFERENCES rooms(id), by_kind TEXT NOT NULL, by_id TEXT NOT NULL, class TEXT NOT NULL, state TEXT NOT NULL, card BLOB NOT NULL, args BLOB NOT NULL, args_sha256 BLOB NOT NULL, created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL, decision BLOB, result BLOB);
CREATE UNIQUE INDEX operations_pending_dedup ON operations(room, by_kind, by_id, kind, args_sha256) WHERE state = 'pending';
CREATE TABLE transcript_offsets (session TEXT NOT NULL REFERENCES sessions(id), path TEXT NOT NULL, acked INTEGER NOT NULL, PRIMARY KEY(session, path));
CREATE TABLE transcript_turns (session TEXT NOT NULL REFERENCES sessions(id), turn TEXT NOT NULL, path TEXT NOT NULL, start INTEGER NOT NULL, PRIMARY KEY(session, turn, path));
CREATE UNIQUE INDEX transcript_turns_path_start ON transcript_turns(session, path, start);
CREATE TABLE shell_jobs (session TEXT NOT NULL REFERENCES sessions(id), job TEXT NOT NULL, PRIMARY KEY(session, job));
CREATE TABLE replies_owed (session TEXT PRIMARY KEY REFERENCES sessions(id), replies TEXT NOT NULL);
CREATE TABLE event_files (seq INTEGER NOT NULL REFERENCES events(seq), sha256 TEXT NOT NULL, media TEXT NOT NULL, PRIMARY KEY(sha256, seq));
CREATE TABLE visuals (id TEXT PRIMARY KEY, room TEXT NOT NULL, author_kind TEXT NOT NULL, author_id TEXT NOT NULL, version INTEGER NOT NULL);
CREATE TABLE retained_boxes (host TEXT NOT NULL REFERENCES hosts(name), box TEXT NOT NULL, room TEXT NOT NULL, session TEXT NOT NULL, slice TEXT NOT NULL, replacement TEXT NOT NULL, retired_at INTEGER NOT NULL, PRIMARY KEY(host, box));
CREATE TABLE room_leftovers (host TEXT NOT NULL REFERENCES hosts(name), room TEXT NOT NULL, box TEXT NOT NULL, slice TEXT NOT NULL, PRIMARY KEY(host, room, box));
CREATE TABLE pr_owners (repo TEXT NOT NULL, number INTEGER NOT NULL, session TEXT NOT NULL REFERENCES sessions(id), goal TEXT NOT NULL, approved_head TEXT NOT NULL, branch TEXT NOT NULL DEFAULT '', head_repo TEXT NOT NULL DEFAULT '', url TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '', author TEXT NOT NULL DEFAULT '', draft INTEGER NOT NULL DEFAULT 0, state TEXT NOT NULL DEFAULT 'open', head TEXT NOT NULL DEFAULT '', review TEXT NOT NULL DEFAULT '', ci TEXT NOT NULL DEFAULT '', merge TEXT NOT NULL DEFAULT '', ci_told TEXT NOT NULL DEFAULT '', seen_reviews INTEGER NOT NULL DEFAULT 0, own_wake_at INTEGER NOT NULL DEFAULT 0, baseline INTEGER NOT NULL DEFAULT 1, meta TEXT NOT NULL DEFAULT '', meta_wake_at INTEGER NOT NULL DEFAULT 0, stack INTEGER, position INTEGER, PRIMARY KEY(repo, number));
CREATE TABLE pr_stack_layers (repo TEXT NOT NULL COLLATE NOCASE, number INTEGER NOT NULL, stack INTEGER NOT NULL, position INTEGER NOT NULL, size INTEGER NOT NULL, PRIMARY KEY(repo, number));

CREATE INDEX turns_session_ended ON turns(session, ended_at);
CREATE INDEX turns_session_started ON turns(session, started_seq);
CREATE INDEX turns_session_started_at ON turns(session, started_at DESC);
CREATE INDEX sessions_room_closed ON sessions(room, closed_at);
CREATE INDEX sessions_parent ON sessions(parent);
CREATE INDEX pr_owners_session ON pr_owners(session);
CREATE INDEX pr_owners_state ON pr_owners(state);
CREATE INDEX operations_state_expires ON operations(state, expires_at);
CREATE INDEX operations_pending_caller ON operations(by_kind, by_id, created_at, id) WHERE state='pending';

CREATE TABLE grants (id TEXT PRIMARY KEY, kind TEXT NOT NULL, room TEXT NOT NULL REFERENCES rooms(id), to_kind TEXT NOT NULL, to_id TEXT NOT NULL, hosts BLOB NOT NULL, expires_at INTEGER, by_kind TEXT NOT NULL, by_id TEXT NOT NULL, created_at INTEGER NOT NULL, revoked_at INTEGER, expired_at INTEGER, reason TEXT NOT NULL DEFAULT '');
CREATE INDEX grants_expiry ON grants(expires_at) WHERE expired_at IS NULL AND revoked_at IS NULL;
CREATE INDEX grants_room_principal ON grants(room, to_id);
CREATE TABLE hostexec_runs (op TEXT PRIMARY KEY REFERENCES operations(id), grant_id TEXT NOT NULL REFERENCES grants(id), host TEXT NOT NULL, scope TEXT NOT NULL, started_at INTEGER NOT NULL, timeout_ms INTEGER NOT NULL, ended_at INTEGER, output_bytes INTEGER NOT NULL DEFAULT 0, stopped TEXT NOT NULL DEFAULT '', lost_at INTEGER);
CREATE INDEX hostexec_runs_grant ON hostexec_runs(grant_id, ended_at);
CREATE INDEX hostexec_runs_pending ON hostexec_runs(ended_at) WHERE ended_at IS NULL;

CREATE TABLE conversation_reads (room TEXT NOT NULL, conversation TEXT NOT NULL, seq INTEGER NOT NULL, PRIMARY KEY(room, conversation));

CREATE TABLE devices (id TEXT PRIMARY KEY, name TEXT NOT NULL, token_sha256 BLOB NOT NULL UNIQUE, paired_at INTEGER NOT NULL, last_seen_at INTEGER NOT NULL, expires_at INTEGER NOT NULL, revoked_at INTEGER, host TEXT NOT NULL DEFAULT '');
CREATE TABLE device_scopes (device TEXT NOT NULL REFERENCES devices(id), scope TEXT NOT NULL, PRIMARY KEY(device, scope));
CREATE TABLE connect_revocations (relay_device TEXT PRIMARY KEY, revoked_at INTEGER NOT NULL);
CREATE TABLE connect_devices (relay_device TEXT PRIMARY KEY, device TEXT NOT NULL UNIQUE REFERENCES devices(id));
CREATE TABLE connect_sessions (id TEXT PRIMARY KEY, relay_device TEXT NOT NULL REFERENCES connect_devices(relay_device), origin TEXT NOT NULL, jkt TEXT NOT NULL, user_id TEXT NOT NULL, epoch INTEGER NOT NULL, generation INTEGER NOT NULL, token_hash BLOB NOT NULL UNIQUE, old1 BLOB, old2 BLOB, old3 BLOB, prev_until INTEGER NOT NULL, created_at INTEGER NOT NULL, access_until INTEGER NOT NULL, grant_end INTEGER NOT NULL, grant_at INTEGER NOT NULL);
CREATE TABLE pairing_codes (id INTEGER PRIMARY KEY CHECK(id=1), code_hash BLOB NOT NULL, scopes BLOB NOT NULL, expires_at INTEGER NOT NULL, tries INTEGER NOT NULL);

CREATE TABLE proxy_auths (id TEXT PRIMARY KEY, provider TEXT NOT NULL, record BLOB NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE search_keys (provider TEXT PRIMARY KEY, key TEXT NOT NULL);
CREATE TABLE accounts (id TEXT PRIMARY KEY, proxy_id TEXT NOT NULL UNIQUE, provider TEXT NOT NULL, label TEXT NOT NULL);
CREATE TABLE account_rooms (account TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE, room TEXT NOT NULL REFERENCES rooms(id), PRIMARY KEY(account, room));
CREATE TABLE account_prefs (account TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE, room TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE, PRIMARY KEY(account, room));
CREATE TABLE signin_warnings (account TEXT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE);

CREATE TABLE runtime_workers (session TEXT NOT NULL, agent TEXT NOT NULL, generation TEXT NOT NULL, provider TEXT NOT NULL, account TEXT NOT NULL, activation INTEGER NOT NULL, PRIMARY KEY(session, agent, generation));
CREATE TABLE box_workspaces (box TEXT PRIMARY KEY REFERENCES boxes(id), generation TEXT NOT NULL, conversations INTEGER NOT NULL);
CREATE TABLE conversation_receipts (session TEXT NOT NULL REFERENCES sessions(id), seq INTEGER NOT NULL, generation TEXT NOT NULL, PRIMARY KEY(session, seq));
CREATE TABLE agent_grants (agent TEXT PRIMARY KEY REFERENCES agents(id) ON DELETE CASCADE, dir TEXT NOT NULL, read_only INTEGER NOT NULL);
CREATE TABLE agent_conversations (session TEXT NOT NULL REFERENCES sessions(id), name TEXT NOT NULL, agent TEXT NOT NULL, generation TEXT NOT NULL, binding BLOB NOT NULL, workspace TEXT NOT NULL, provider TEXT NOT NULL, PRIMARY KEY(session, name));
CREATE INDEX agent_conversations_agent ON agent_conversations(agent);
CREATE TABLE turn_conversations (turn TEXT PRIMARY KEY REFERENCES turns(id), generation TEXT NOT NULL, workspace TEXT NOT NULL);
CREATE TABLE session_handoffs (session TEXT PRIMARY KEY REFERENCES sessions(id), generation TEXT NOT NULL, request TEXT NOT NULL, target BLOB NOT NULL, expires INTEGER NOT NULL, summary TEXT, carrier TEXT NOT NULL DEFAULT '');
CREATE TABLE session_conversations (session TEXT PRIMARY KEY REFERENCES sessions(id), turn TEXT NOT NULL, generation TEXT NOT NULL, binding BLOB NOT NULL, recovery TEXT NOT NULL, workspace TEXT NOT NULL);
CREATE TABLE session_accounts (session TEXT PRIMARY KEY REFERENCES sessions(id), account TEXT NOT NULL);

CREATE TABLE client_replays (method TEXT NOT NULL, caller_kind TEXT NOT NULL, caller_id TEXT NOT NULL, client_id TEXT NOT NULL, ref TEXT NOT NULL, created_at INTEGER NOT NULL, PRIMARY KEY(method, caller_kind, caller_id, client_id));

CREATE TABLE questions (id TEXT PRIMARY KEY, room TEXT NOT NULL REFERENCES rooms(id), session TEXT NOT NULL REFERENCES sessions(id), text TEXT NOT NULL, state TEXT NOT NULL, answer TEXT NOT NULL DEFAULT '', asked_at INTEGER NOT NULL, answered_at INTEGER, meanwhile TEXT NOT NULL DEFAULT '', blocked INTEGER NOT NULL DEFAULT 0);
CREATE INDEX questions_room_state ON questions(room, state, asked_at);
CREATE INDEX questions_session_pending ON questions(session, asked_at) WHERE state='pending';
CREATE TABLE goals (room TEXT NOT NULL REFERENCES rooms(id), number INTEGER NOT NULL, session TEXT REFERENCES sessions(id), text TEXT NOT NULL, done_when TEXT NOT NULL, state TEXT NOT NULL, summary TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, folded_goal INTEGER NOT NULL DEFAULT 0, folded_item INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(room, number));
CREATE UNIQUE INDEX goals_holder ON goals(session) WHERE state='active';
CREATE TABLE goal_items (room TEXT NOT NULL, goal INTEGER NOT NULL, number INTEGER NOT NULL, text TEXT NOT NULL, state TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, parent INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(room, goal, number), FOREIGN KEY(room, goal) REFERENCES goals(room, number));
CREATE TABLE goal_journal (room TEXT NOT NULL, goal INTEGER NOT NULL, number INTEGER NOT NULL, at INTEGER NOT NULL, by_kind TEXT NOT NULL, by_id TEXT NOT NULL, text TEXT NOT NULL, PRIMARY KEY(room, goal, number), FOREIGN KEY(room, goal) REFERENCES goals(room, number));
CREATE TABLE checkins (session TEXT PRIMARY KEY REFERENCES sessions(id), reported_at INTEGER NOT NULL DEFAULT 0, report_seq INTEGER NOT NULL DEFAULT 0, silent_turn TEXT NOT NULL DEFAULT '', progress INTEGER NOT NULL DEFAULT 0, told INTEGER NOT NULL DEFAULT 0, told_at INTEGER NOT NULL DEFAULT 0, failure TEXT NOT NULL DEFAULT '');


CREATE TABLE subscriptions (id TEXT PRIMARY KEY, scope TEXT NOT NULL, room TEXT REFERENCES rooms(id), session TEXT REFERENCES sessions(id), every_ms INTEGER NOT NULL, wake_kind TEXT NOT NULL, wake_id TEXT NOT NULL, run_image TEXT NOT NULL, run_size TEXT NOT NULL, created_at INTEGER NOT NULL, enabled INTEGER NOT NULL DEFAULT 1, due_at INTEGER NOT NULL DEFAULT 0, hold_until INTEGER NOT NULL DEFAULT 0, failures INTEGER NOT NULL DEFAULT 0, last_at INTEGER NOT NULL DEFAULT 0, last_result TEXT NOT NULL DEFAULT '', run_host TEXT NOT NULL DEFAULT '', last_seq INTEGER NOT NULL DEFAULT 0);
CREATE INDEX subscriptions_room ON subscriptions(room);
CREATE TABLE subscription_events (sub TEXT NOT NULL REFERENCES subscriptions(id), event_type TEXT NOT NULL, PRIMARY KEY(sub, event_type));
CREATE TABLE subscription_args (sub TEXT NOT NULL REFERENCES subscriptions(id), pos INTEGER NOT NULL, arg TEXT NOT NULL, PRIMARY KEY(sub, pos));
CREATE TABLE subscription_files (sub TEXT NOT NULL REFERENCES subscriptions(id), path TEXT NOT NULL, body TEXT NOT NULL, PRIMARY KEY(sub, path));
CREATE TABLE subscription_runs (id TEXT PRIMARY KEY, sub TEXT NOT NULL UNIQUE, room TEXT, host TEXT NOT NULL, size TEXT NOT NULL, started_at INTEGER NOT NULL);
CREATE TABLE workflow_runs (id TEXT PRIMARY KEY, room TEXT NOT NULL REFERENCES rooms(id), session TEXT NOT NULL UNIQUE REFERENCES sessions(id), name TEXT NOT NULL, description TEXT NOT NULL, script TEXT NOT NULL, args TEXT NOT NULL, profiles TEXT NOT NULL, repo TEXT NOT NULL, commit_sha TEXT NOT NULL, image TEXT NOT NULL, state TEXT NOT NULL, result TEXT NOT NULL DEFAULT '', started_at INTEGER NOT NULL, ended_at INTEGER NOT NULL DEFAULT 0, resumes TEXT NOT NULL DEFAULT '', version INTEGER NOT NULL DEFAULT 1, status_lines TEXT NOT NULL DEFAULT '[]', paused INTEGER NOT NULL DEFAULT 0, sub TEXT NOT NULL DEFAULT '', key TEXT NOT NULL DEFAULT '', paused_steps TEXT NOT NULL DEFAULT '[]', released_steps TEXT NOT NULL DEFAULT '[]', served TEXT NOT NULL DEFAULT '');
CREATE INDEX workflow_runs_room ON workflow_runs(room, started_at);
CREATE UNIQUE INDEX workflow_runs_service ON workflow_runs(sub) WHERE sub!='' AND key='' AND state='running';
CREATE TABLE workflow_steps (run TEXT NOT NULL REFERENCES workflow_runs(id), key TEXT NOT NULL, parent TEXT NOT NULL, kind TEXT NOT NULL, name TEXT NOT NULL, phase TEXT NOT NULL, profile TEXT NOT NULL, detail TEXT NOT NULL, state TEXT NOT NULL, result TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL DEFAULT '', transcript TEXT NOT NULL DEFAULT '', input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0, cache_read_tokens INTEGER NOT NULL DEFAULT 0, cache_write_tokens INTEGER NOT NULL DEFAULT 0, started_at INTEGER NOT NULL, ended_at INTEGER NOT NULL DEFAULT 0, version INTEGER NOT NULL DEFAULT 0, lane TEXT NOT NULL DEFAULT '', progress_offset INTEGER NOT NULL DEFAULT 0, tool_calls INTEGER NOT NULL DEFAULT 0, last_activity INTEGER NOT NULL DEFAULT 0, event INTEGER NOT NULL DEFAULT 0, raw_text TEXT NOT NULL DEFAULT '', PRIMARY KEY(run, key));
CREATE TABLE workflow_scripts (run TEXT NOT NULL REFERENCES workflow_runs(id), version INTEGER NOT NULL, script TEXT NOT NULL, created_at INTEGER NOT NULL, PRIMARY KEY(run, version));
CREATE TABLE issue_owners (repo TEXT NOT NULL, number INTEGER NOT NULL, session TEXT NOT NULL REFERENCES sessions(id), url TEXT NOT NULL, title TEXT NOT NULL, author TEXT NOT NULL, state TEXT NOT NULL, own_wake_at INTEGER NOT NULL DEFAULT 0, meta TEXT NOT NULL DEFAULT '', meta_wake_at INTEGER NOT NULL DEFAULT 0, baseline INTEGER NOT NULL DEFAULT 1, PRIMARY KEY(repo, number));
CREATE INDEX issue_owners_session ON issue_owners(session);
CREATE INDEX issue_owners_state ON issue_owners(state);
CREATE TABLE local_usage (model TEXT PRIMARY KEY, requests INTEGER NOT NULL, input_tokens INTEGER NOT NULL, output_tokens INTEGER NOT NULL, cache_read_tokens INTEGER NOT NULL, cache_write_tokens INTEGER NOT NULL, last_at INTEGER NOT NULL);
CREATE TABLE github_feeds (repo TEXT NOT NULL, feed TEXT NOT NULL, etag TEXT NOT NULL, cursor TEXT NOT NULL, PRIMARY KEY(repo, feed));
CREATE TABLE subscription_where (sub TEXT NOT NULL REFERENCES subscriptions(id), pos INTEGER NOT NULL, clause TEXT NOT NULL, PRIMARY KEY(sub, pos));
CREATE TABLE subscription_queue (sub TEXT NOT NULL REFERENCES subscriptions(id), seq INTEGER NOT NULL, PRIMARY KEY(sub, seq));
CREATE TABLE session_branches (repo TEXT NOT NULL, branch TEXT NOT NULL, session TEXT NOT NULL REFERENCES sessions(id), created_at INTEGER NOT NULL, PRIMARY KEY(repo, branch, session));
CREATE INDEX session_branches_session ON session_branches(session);
CREATE TABLE workflow_settings (room TEXT PRIMARY KEY, settings TEXT NOT NULL);
CREATE TABLE services (id TEXT PRIMARY KEY, room TEXT NOT NULL REFERENCES rooms(id), name TEXT NOT NULL, spec BLOB NOT NULL, generation INTEGER NOT NULL, host TEXT REFERENCES hosts(name), cpu_milli INTEGER NOT NULL, mem_bytes INTEGER NOT NULL, disk_bytes INTEGER NOT NULL, image_bytes INTEGER NOT NULL DEFAULT 0, image_estimate INTEGER NOT NULL DEFAULT 0, want TEXT NOT NULL, state TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '', cause TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL DEFAULT '', last_state TEXT NOT NULL DEFAULT '', deployed_generation INTEGER NOT NULL DEFAULT 0, image_ref TEXT NOT NULL DEFAULT '', previous_ref TEXT NOT NULL DEFAULT '', target_ref TEXT NOT NULL DEFAULT '', deployed_spec TEXT NOT NULL DEFAULT '', unit_sha TEXT NOT NULL DEFAULT '', restarts INTEGER NOT NULL DEFAULT 0, since INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL, placed_at INTEGER NOT NULL DEFAULT 0, rev INTEGER NOT NULL DEFAULT 0, by_kind TEXT NOT NULL, by_id TEXT NOT NULL, feed_in INTEGER NOT NULL DEFAULT 0, feed_out INTEGER NOT NULL DEFAULT 0, feed_last_at INTEGER NOT NULL DEFAULT 0);
CREATE UNIQUE INDEX services_room_name ON services(room, name) WHERE want != 'remove';
CREATE INDEX services_host ON services(host) WHERE host IS NOT NULL;
CREATE TABLE service_secrets (service TEXT NOT NULL REFERENCES services(id), name TEXT NOT NULL, value BLOB NOT NULL, set_at INTEGER NOT NULL, PRIMARY KEY(service, name));
CREATE TABLE service_leftovers (host TEXT NOT NULL REFERENCES hosts(name), room TEXT NOT NULL, service TEXT NOT NULL, PRIMARY KEY(host, service));
CREATE TABLE service_image_sizes (room TEXT NOT NULL, source TEXT NOT NULL, bytes INTEGER NOT NULL, measured_at INTEGER NOT NULL, PRIMARY KEY(room, source));
CREATE TABLE service_feed_messages (service TEXT NOT NULL REFERENCES services(id), id TEXT NOT NULL, at INTEGER NOT NULL, PRIMARY KEY(service, id));
CREATE TABLE service_outbox (id TEXT PRIMARY KEY, service TEXT NOT NULL REFERENCES services(id), room TEXT NOT NULL REFERENCES rooms(id), recipient TEXT NOT NULL, text TEXT NOT NULL, created_at INTEGER NOT NULL, acked_at INTEGER NOT NULL DEFAULT 0);
CREATE INDEX service_outbox_pending ON service_outbox(service, created_at) WHERE acked_at = 0;

CREATE TABLE discord_routes (guild TEXT NOT NULL, channel TEXT NOT NULL, room TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE, session TEXT NOT NULL, instructions TEXT NOT NULL DEFAULT '', policy TEXT NOT NULL DEFAULT '', policy_resolved TEXT NOT NULL DEFAULT '', bots INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(guild,channel));
CREATE TABLE discord_outbox (id INTEGER PRIMARY KEY, room TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE, session TEXT NOT NULL, channel TEXT NOT NULL, message TEXT NOT NULL, text TEXT NOT NULL, group_key TEXT NOT NULL DEFAULT '', attempts INTEGER NOT NULL DEFAULT 0, due_at INTEGER NOT NULL DEFAULT 0);

CREATE TABLE discord_messages (message TEXT PRIMARY KEY, room TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE);
CREATE TABLE discord_owned (room TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE, guild TEXT NOT NULL, kind TEXT NOT NULL, path TEXT NOT NULL, id TEXT NOT NULL, channel TEXT NOT NULL DEFAULT '', content TEXT NOT NULL DEFAULT '', PRIMARY KEY(room,guild,kind,path));

CREATE INDEX discord_outbox_group ON discord_outbox(group_key,id);
CREATE TABLE workflow_subscriptions (sub TEXT PRIMARY KEY REFERENCES subscriptions(id) ON DELETE CASCADE, script TEXT NOT NULL, args TEXT NOT NULL, key TEXT NOT NULL, latest INTEGER NOT NULL, parent TEXT NOT NULL, include_own INTEGER NOT NULL);
CREATE TABLE workflow_queue (id INTEGER PRIMARY KEY AUTOINCREMENT, sub TEXT NOT NULL REFERENCES subscriptions(id) ON DELETE CASCADE, key TEXT NOT NULL, seq INTEGER NOT NULL, body TEXT NOT NULL, run TEXT NOT NULL DEFAULT '', boot TEXT NOT NULL DEFAULT '', handovers INTEGER NOT NULL DEFAULT 0);
CREATE INDEX workflow_queue_key ON workflow_queue(sub,key,id);
CREATE TABLE workflow_state (sub TEXT NOT NULL REFERENCES subscriptions(id) ON DELETE CASCADE, key TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY(sub,key));
CREATE TABLE workflow_streaks (sub TEXT NOT NULL REFERENCES subscriptions(id) ON DELETE CASCADE, key TEXT NOT NULL, PRIMARY KEY(sub,key));

CREATE TABLE room_pr_observed (room TEXT NOT NULL, repo TEXT NOT NULL, number INTEGER NOT NULL, snapshot TEXT NOT NULL, PRIMARY KEY(room,repo,number), FOREIGN KEY(room,repo) REFERENCES room_repos(room,repo) ON DELETE CASCADE);

CREATE TABLE discord_dm_routes (channel TEXT PRIMARY KEY, guild TEXT NOT NULL, room TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE);
CREATE TABLE agents (id TEXT PRIMARY KEY, session TEXT NOT NULL REFERENCES sessions(id), turn TEXT NOT NULL, name TEXT NOT NULL, state TEXT NOT NULL, transcript TEXT NOT NULL DEFAULT '', start_offset INTEGER NOT NULL DEFAULT 0, started_at INTEGER NOT NULL, ended_at INTEGER NOT NULL DEFAULT 0, model TEXT NOT NULL DEFAULT '', input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0, cache_read_tokens INTEGER NOT NULL DEFAULT 0, cache_write_tokens INTEGER NOT NULL DEFAULT 0, run TEXT NOT NULL DEFAULT '', node TEXT NOT NULL DEFAULT '');
CREATE TABLE browsers (name TEXT PRIMARY KEY);
CREATE TABLE agy_limits (account TEXT PRIMARY KEY, until INTEGER NOT NULL);
CREATE TABLE agy_accounts (id TEXT PRIMARY KEY, label TEXT NOT NULL, created INTEGER NOT NULL);
CREATE TABLE agy_account (one INTEGER PRIMARY KEY CHECK (one=1), active TEXT NOT NULL DEFAULT '', held INTEGER NOT NULL DEFAULT 0, target TEXT NOT NULL DEFAULT '', stuck_host TEXT NOT NULL DEFAULT '');
CREATE TABLE wf_runs (id TEXT PRIMARY KEY, room TEXT NOT NULL REFERENCES rooms(id), session TEXT NOT NULL REFERENCES sessions(id), name TEXT NOT NULL, description TEXT NOT NULL, script TEXT NOT NULL, version INTEGER NOT NULL, args TEXT NOT NULL, profiles TEXT NOT NULL, inbox INTEGER NOT NULL, state TEXT NOT NULL, status TEXT NOT NULL DEFAULT '', status_at INTEGER NOT NULL DEFAULT 0, result TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '', input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0, cache_read_tokens INTEGER NOT NULL DEFAULT 0, cache_write_tokens INTEGER NOT NULL DEFAULT 0, client_id TEXT NOT NULL DEFAULT '', started_at INTEGER NOT NULL, ended_at INTEGER NOT NULL DEFAULT 0);
CREATE INDEX wf_runs_room ON wf_runs(room, started_at);
CREATE INDEX wf_runs_session ON wf_runs(session, state);
CREATE UNIQUE INDEX wf_runs_inbox ON wf_runs(room, name) WHERE inbox=1 AND state IN ('running','idle');
CREATE UNIQUE INDEX wf_runs_client ON wf_runs(session, client_id) WHERE client_id!='';
CREATE TABLE wf_nodes (run TEXT NOT NULL REFERENCES wf_runs(id), key TEXT NOT NULL, seq INTEGER NOT NULL, kind TEXT NOT NULL, label TEXT NOT NULL, phase TEXT NOT NULL, lane TEXT NOT NULL, item TEXT NOT NULL, name TEXT NOT NULL, profile TEXT NOT NULL, detail TEXT NOT NULL, state TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '', result TEXT NOT NULL DEFAULT '', raw_text TEXT NOT NULL DEFAULT '', agent TEXT NOT NULL DEFAULT '', branch TEXT NOT NULL DEFAULT '', commit_sha TEXT NOT NULL DEFAULT '', tool_calls INTEGER NOT NULL DEFAULT 0, last_activity INTEGER NOT NULL DEFAULT 0, progress_offset INTEGER NOT NULL DEFAULT 0, model TEXT NOT NULL DEFAULT '', input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0, cache_read_tokens INTEGER NOT NULL DEFAULT 0, cache_write_tokens INTEGER NOT NULL DEFAULT 0, started_at INTEGER NOT NULL, ended_at INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(run, key));
CREATE TABLE wf_inbox (id TEXT PRIMARY KEY, room TEXT NOT NULL REFERENCES rooms(id), name TEXT NOT NULL, key TEXT NOT NULL, from_kind TEXT NOT NULL, from_id TEXT NOT NULL, sub TEXT NOT NULL, text TEXT NOT NULL, data TEXT NOT NULL, event TEXT NOT NULL, state TEXT NOT NULL, run TEXT NOT NULL DEFAULT '', stage TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, taken_at INTEGER NOT NULL DEFAULT 0, ended_at INTEGER NOT NULL DEFAULT 0);
CREATE TABLE wf_steers (id INTEGER PRIMARY KEY AUTOINCREMENT, run TEXT NOT NULL REFERENCES wf_runs(id), name TEXT NOT NULL, text TEXT NOT NULL, created_at INTEGER NOT NULL);
CREATE INDEX wf_inbox_name ON wf_inbox(room, name, state);
CREATE INDEX wf_inbox_run ON wf_inbox(run, state);
CREATE INDEX agents_run ON agents(run) WHERE run!='';
CREATE TABLE wf_inbox_subscriptions (sub TEXT PRIMARY KEY REFERENCES subscriptions(id) ON DELETE CASCADE, name TEXT NOT NULL, key TEXT NOT NULL, latest INTEGER NOT NULL, include_own INTEGER NOT NULL);
CREATE TABLE wf_node_steers (id INTEGER PRIMARY KEY AUTOINCREMENT, run TEXT NOT NULL REFERENCES wf_runs(id), node TEXT NOT NULL, text TEXT NOT NULL, created_at INTEGER NOT NULL);
CREATE INDEX wf_node_steers_node ON wf_node_steers(run, node);
CREATE TABLE provider_activations (provider TEXT PRIMARY KEY, account TEXT NOT NULL, generation INTEGER NOT NULL, state TEXT NOT NULL, target TEXT NOT NULL, attempt INTEGER NOT NULL, live_account TEXT NOT NULL, live_generation INTEGER NOT NULL, detail TEXT NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE provider_activation_seq (one INTEGER PRIMARY KEY CHECK (one=1), generation INTEGER NOT NULL, revision INTEGER NOT NULL);
CREATE TABLE agy_cutover (one INTEGER PRIMARY KEY CHECK (one=1), id TEXT NOT NULL, state TEXT NOT NULL, started_at INTEGER NOT NULL, verified_at INTEGER NOT NULL);
CREATE TABLE agy_cutover_hosts (cutover TEXT NOT NULL, registration INTEGER NOT NULL, host TEXT NOT NULL, verified INTEGER NOT NULL, detail TEXT NOT NULL, at INTEGER NOT NULL, PRIMARY KEY(cutover, registration));
CREATE TABLE host_registrations (id INTEGER PRIMARY KEY AUTOINCREMENT, host TEXT NOT NULL, ssh TEXT NOT NULL, origin TEXT NOT NULL, closed_at INTEGER NOT NULL DEFAULT 0);
CREATE UNIQUE INDEX host_registrations_open ON host_registrations(host) WHERE closed_at=0;
CREATE TRIGGER host_registration_add AFTER INSERT ON hosts BEGIN INSERT INTO host_registrations(host,ssh,origin) VALUES(new.name,new.ssh,'live'); END;
CREATE TRIGGER host_registration_remove AFTER DELETE ON hosts BEGIN UPDATE host_registrations SET closed_at=max(1,CAST(unixepoch('subsec')*1000 AS INTEGER)) WHERE host=old.name AND closed_at=0; END;
CREATE TRIGGER host_registration_move AFTER UPDATE OF ssh ON hosts WHEN old.ssh!='' AND new.ssh!=old.ssh BEGIN UPDATE host_registrations SET closed_at=max(1,CAST(unixepoch('subsec')*1000 AS INTEGER)) WHERE host=old.name AND closed_at=0; INSERT INTO host_registrations(host,ssh,origin) VALUES(new.name,new.ssh,'live'); END;
CREATE TRIGGER host_registration_provisioned AFTER UPDATE OF ssh ON hosts WHEN old.ssh='' AND new.ssh!='' BEGIN UPDATE host_registrations SET ssh=new.ssh WHERE host=new.name AND closed_at=0; END;

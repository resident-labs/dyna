---
name: dyna-diagnose
description: Root only. Use when a session, box or turn looks stuck, slow or failed (a failure notice, a stall check-in), a host is full or unreachable, or before you report a Dyna bug.
dyna-audience: root
---

# Diagnose sessions, boxes and hosts

Check the session's workspace box, the turn in its provider runtime and the host. Start with the
cheapest reads. The last actions in section 6 can lose work.

## 1. Which part is stuck

`dyna_children` shows each child's state, startup step and wait. Run `dyna session list --json`
for the room. Save `seq` for step 3. Page with `--after NEXT` using the returned `next` value.
Use `--parent SESSION` for immediate children only. Without `--json` you get only the session list.

| Each entry in `sessions` shows | Means | Next |
|---|---|---|
| `boxState` pending, `boxReason` set | waiting for a place | table in step 4 |
| creating or starting for minutes | a start step is slow | `start.step`, step 4 |
| `turn` and `activity` set | a turn is running | step 2 |
| `waiting.kind` is `provider` | `waiting.name` gives the reason | for `Pi packages`, see dyna-extend |
| other `waiting`, no `turn` | waiting on jobs, children or the owner | normal |
| `stopped` | quiet for 10 minutes; the next input starts it again | normal |
| `failed` | the box failed | its cause, step 3 |
| `lost` | its host stopped answering; it waits for that host, never moves | step 5 |
| `lastOutcome` failed | the last turn failed; its input is kept | its cause, step 3 |

`activity` `waiting for model` for many minutes points at the model or account (step 4, turns).

## 2. What the turn did

For a failed turn, read its `cause` in step 3 first: a `model_failed` turn needs no transcript.
Otherwise `dyna transcript SESSION` shows recent turns and one line per tool call. Look for the same
call repeated, a command that never returns, a run of failed calls, or a question nobody answered.

## 3. What the engine saw

Set N to step 1's `seq` plus 1 (`--before-seq` is exclusive). Page back with the oldest returned seq.
Without N the log starts at the oldest event. Filter by session or box ID in the shell, for example:
`dyna room log --type box.changed --before-seq N --json | jq --arg id "$id" '.events[] | select(.body.session == $id or .body.box == $id)'`

For a failed turn, read the typed `cause` in `turn.ended` before opening its transcript in step 2 or reading the raw `error`. A `model_failed` turn needs no transcript or raw provider `error` (section 4). Its raw `error` stays in the event log as diagnostic detail.

| Type | Carries |
|---|---|
| `box.changed` | `from`, `to`, `host`, and for a failure `cause`, `phase` and `reason` |
| `turn.ended` | `outcome`, and for a failed turn `cause` and `error` |
| `session.failed`, `session.notice` | what failed, or what a box could not set up |
| `box.pressure` | `kind` `high`: memory throttled; `max`: at its memory limit or a process OOM-killed |
| `tool.failed`, `image.failed`, `host.disk_low`, `engine.restarted`, `checkin.due` | as named |

`dyna subscription events` describes most types. For a workflow, `dyna workflow status RUN` gives its nodes,
inbox items and result, and `dyna workflow node RUN KEY` one node's prompt and result; steering and `--continue` are in dyna-workflows.

## 4. Causes and what to do

For a failed box, read `box.changed` first. Restart discards its volume, including unpushed work.

| Cause | Do |
|---|---|
| `create_failed`, `start_failed` | `dyna session restart SESSION`. A new box may already have had its one automatic retry on another host. Several on one host: `dyna host list`, step 5 |
| `no_hello` | the box agent never connected: `dyna session restart SESSION`; again on the same host, step 5 |
| `engine_restarted` | the engine restarted while it created the box: `dyna session restart SESSION` |
| `host_lost` | its host was removed as gone for good: `dyna session restart SESSION` gives a new, empty box elsewhere |
| `nested_device_missing`, `kvm_device_missing` | the host lacks the device: start the work again with `dyna session start --name NAME --profile PROFILE --host HOST` on another host |

For a failed turn, read `cause` in `turn.ended`. Distinguish the two quota notices:
- **Quota reached.** Dyna checks for another eligible account with the same provider and rechecks if Antigravity usage lags. Waiting sessions retry automatically after a switch or reset. Leave their profiles unchanged. Changing profiles can redirect a retry to another model or provider even if the original one recovers seconds later.
- **Automatic switch failed, provider held.** Tell the owner to check `dyna account list --runtimes` and recover the provider. A quota reset will not fix a held runtime.

| Cause | Do |
|---|---|
| `model_failed` | No transcript needed. A `turn.ended` or `session.failed` failure delivered to the parent is terminal. Otherwise check for a pending retry before intervening. Depending on the harness, Dyna retries at the reported reset or backs off from 5 minutes to 1 hour, up to 8 attempts. A short cooldown may still be inside the running turn. For persistent terminal failures, check `dyna_usage` and the owner CLI’s `dyna account quota` before choosing another model or provider (step 6). |
| `output_limit` | post to it to continue in smaller pieces |
| `harness_failed` | check the error and box state. A failed provider worker does not mean the workspace needs replacing |
| `setup_failed` | the box could not set up the repository: the turn's `error` says why |

A pending box (`boxReason`): After 5 minutes pending admission, the parent and room root receive a system notice with the blocking reason, reservation holders and next steps; `dyna host list` shows current reservations and free disk.

| Reason | Do |
|---|---|
| `cpu`, `memory` | hosts are full: close finished sessions, start the next one smaller, or add machines (dyna-nodes) |
| `disk` | the host is below its disk floor: close finished sessions, which frees their volumes |
| `room-limit` | the room's CPU or memory cap: close sessions, or raise it (dyna-admin) |
| `room-host` | the room's host rule allows no ready host (dyna-admin, dyna-nodes) |
| `no-ready-host` | no host takes it: `dyna host list` for `degraded` or `agents off` |
| `pool-node`, `pool-failed` | the room's pool is bringing a node, or its script failed: step 5, dyna-nodes |
| `gpu`, `no-gpu` | every card is taken, or no ready host has one (dyna-nodes) |
| `create-retry`, `other-host-create-retry` | the engine is retrying a failed creation: wait |

A slow start step: `updating Dyna on host` follows a deploy and waits for the new binary on a slow
link; `preparing image` builds the image (`image.failed` if it fails); `mounting shared folder`
stalls where `dyna host list` says the shared folder mount is unavailable.

A stall check-in names a goal holder with nothing moving. For `model_failed`, check for a pending retry or quota hold first (section 4). Otherwise read the transcript. Post if the session is idle, use the tables above for a failed box or turn, or decide an outstanding request (`op.requested`, see dyna-admin).

A slow turn in a small box is often the box itself: an agent-size box has 1 CPU, and a build there
starves the agent. Heavy work belongs in a box with a larger `size`: a session that already has one, or a new child.

## 5. The machine

The `dyna …` commands here are the owner CLI (dyna-admin): bash with host set to the
engine host named in your prompt.
- `dyna host list`: disk `ok` or `low`, `degraded` (three failed probes: no new boxes or runners),
  `box creation failed` (three in a row), `agents` and `ci` switches, runners, CI image build failures.
- A lost box comes back with its host, and `dyna session restart SESSION` refuses it until it is failed.
  Removing a host gone for good is in dyna-nodes; it fails its boxes and loses unpushed work.
- The engine journal: `systemctl --user list-units 'dyna*' --no-pager` names the engine's unit; set
  `UNIT` to it and run `journalctl --user -u "$UNIT" --since -1h --no-pager`. Search the output for
  the box ID: `lifecycle step BOX_ID: …` is the raw error of a failed creation; `pool NAME:` lines are
  a pool script's output; `git route: upstream request failed` is a push or fetch GitHub refused.
- On the box's host (`host` in `dyna session list`): `podman ps -a --filter name=BOX_ID` shows its
  container, and `systemctl --user status dyna-BOX_ID.slice` its CPU, memory and tasks.

Host changes (`dyna host remove NAME`, `dyna host set NAME --agents off`, `--clear-create-problem` once
the cause is fixed) reach every room: dyna-admin says when they are yours to run.

## 6. Act, cheapest first

| Action | When | Cost |
|---|---|---|
| wait | stopped, waiting, pending on capacity, lost | none |
| post to the session | idle stall, failed turn, a question it is stuck on | one turn |
| `dyna session stop SESSION` | a turn looping or running away, or a model retry to cancel | the turn's work in flight |
| `dyna session set-profile SESSION PROFILE` | persistent terminal failures or a deliberate move | can redirect a retry and start a new conversation |
| `dyna session refresh SESSION` | a live box that misbehaves | a container restart |
| `dyna session restart SESSION` | failed box or never-created pending box | failed box loses its volume |
| `dyna session close SESSION` | finished, or not worth saving | the box and its whole subtree; no undo |
| `dyna room pause` | a runaway that spends money, such as sessions starting sessions | the whole room stops |

A refresh waits for the running turn, jobs and terminals. Before closing a session, check
`dyna session responsibilities SESSION`. Move any child to keep with `dyna session move SESSION NEW_PARENT`.
Note the original `profile` and `parent` before changing either so you can restore them.

A paused room starts no boxes and delivers no inputs, even to you. Running turns continue.
Use `dyna room resume` in the same turn or the owner will have to resume the room.
Check `dyna session list` for a ready box and a new turn or a later successful `lastOutcome`.

## Box lost before its work was pushed

The engine keeps each session's full transcript on its host, at `<data>/rooms/<room>/transcripts/<session>/*.jsonl`
(`<data>`: the engine's data directory, from `systemctl --user cat` of its unit), and it outlives the box. It holds every
tool call's full arguments, which `dyna transcript SESSION` clips. Root reads it with bash on the engine host.
- `edit` and `write` calls rebuild exactly. A call is an item of an assistant message's `message.content`:
  `{"type":"toolCall","id","name":"write","arguments":{"path","content"}}` or `{..."name":"edit","arguments":{"path",
  "edits":[{"oldText","newText"}]}}`. Its result is a later message with `message.role` `toolResult` and `message.toolCallId`
  equal to the call's `id`: skip every call whose result has `isError` true, since it changed nothing.
- `bash` changes come back only sometimes: redo them from their commands (`sed -i`, a formatter, a generator). Build
  output and installed tools are gone.
Replay in file order, which is chronological: successful writes, edits and recovered bash changes interleaved as they
happened, onto a fresh checkout on a new branch, so each edit sees the file as it was then. Push the branch and tell the
session's parent what it holds and what could not be rebuilt.

## CI jobs

First the checks in dyna-ci, "When runs look stuck". Then `dyna host list`: hosts with `ci`
on, their runners, `degraded`, and a room's CI runner image that failed to build.

## Reporting a Dyna bug

Send it where AGENTS.md says Dyna bugs go, with: room, session and box IDs, host, the UTC time
window, the event seqs, the `cause`, `reason` and `error` you read, the journal lines, and what you
tried with each result.

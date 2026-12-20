---
name: dyna-diagnose
description: Root only. Use when a session, box or turn is stuck, slow or failed, a stall check-in arrives, a host is full or down, or before filing a Dyna bug.
dyna-audience: root
---

# Diagnose sessions, boxes and hosts

Start with the cheapest reads. Later recovery actions can discard unpushed work.

## 1. Locate the stuck layer

Check `dyna_children` and `dyna session list --json` (save `seq` for step 2, page with `--after NEXT`, filter with `--parent SESSION`).

- `boxState` `pending` with `boxReason` -> pending table below (after 5 minutes Dyna sends a notice with holders and next steps).
- `creating` or `starting` for minutes -> inspect `start.step` (`updating Dyna on host` waits on binary transfer, `preparing image` builds the image, `mounting shared folder` means host FUSE failed).
- `turn` + `activity` set -> turn running (`waiting for model` for minutes points to model/account).
- `waiting.kind` `provider` -> `waiting.name` says why (for `Pi packages`, see `dyna-extend`). Other `waiting` with no `turn`, or `stopped` (10m idle), is normal.
- `failed` or `lastOutcome` `failed` -> read room log cause first (step 2).
- `lost` -> host stopped answering. Box waits for that host and never moves automatically.

## 2. Read events before transcripts

Query with `N = seq + 1` (`--before-seq` is exclusive, and omitting it starts at the oldest event):

```bash
dyna room log --type box.changed --before-seq N --json \
  | jq --arg id "$id" '.events[] | select(.body.session == $id or .body.box == $id)'
```

Key types (`dyna subscription events` lists more): `box.changed` (`cause`, `phase`, `reason`), `turn.ended` (`outcome`, `cause`, `error`), `session.failed`, `session.notice`, `box.pressure` (`high` = throttled, `max` = OOM/limit), `tool.failed`, `image.failed`, `host.disk_low`, `engine.restarted`, `checkin.due`.

Read `turn.ended` `cause` before opening a transcript (`model_failed` needs no transcript or raw provider `error`). Otherwise run `dyna transcript SESSION` to spot loops, hung commands or unanswered questions. For workflows, run `dyna workflow status RUN` and `dyna workflow node RUN KEY` (`dyna-workflows`).

## 3. Causes and fixes

**Failed box (`box.changed`):**
- `create_failed`, `start_failed`: `dyna session restart SESSION` (unpinned new boxes already get 1 auto-retry elsewhere). Repeated on one host -> check `dyna host list`.
- `no_hello`, `engine_restarted`, `host_lost`: `dyna session restart SESSION`.
- `nested_device_missing`, `kvm_device_missing`: start on a host with the device via `dyna session start --host HOST …`.

**Failed turn (`turn.ended`):**
- `model_failed`: no transcript needed. A `turn.ended` or `session.failed` delivered to parent is terminal. Otherwise check pending retries first (Dyna retries at reported reset or backs off 5m–1h up to 8 attempts, and short cooldowns stay inside the turn). On **quota reached**, Dyna auto-switches eligible accounts or waits for reset, so leave the profile unchanged. On **automatic switch failed, provider held**, tell the owner to inspect `dyna account list --runtimes` and recover with `dyna account activate` (quota reset will not clear a hold). On persistent terminal failures, check `dyna_usage` and owner CLI `dyna account quota` before switching profiles.
- `output_limit`: post to continue in smaller pieces.
- `harness_failed`: check error and box state. A failed provider worker rarely requires replacing the workspace.
- `setup_failed`: read `error` for the repo or harness setup failure.

**Pending box (`boxReason`):**
- `cpu`, `memory`, `disk`: close finished sessions, shrink boxes, or add capacity (`dyna-nodes`).
- `room-limit`, `room-host`: raise cap or fix room host rule (`dyna-admin`).
- `no-ready-host`: check `dyna host list` for `degraded` or `agents off`.
- `pool-node`, `pool-failed`, `gpu`, `no-gpu`: see `dyna-nodes`.
- `create-retry`, `other-host-create-retry`: engine is retrying, wait.

**Stalls and slow turns**: on a stall check-in, check pending retry/quota hold first, then transcript, idle wake, or pending `op.requested` (`dyna-admin`). An `agent` box has 1 CPU, so builds there starve the turn and belong on a larger box. For stuck CI, run `dyna-ci` triage first, then check `dyna host list` for `ci`, `degraded` or CI image errors.

## 4. Inspect host and engine (owner CLI on engine host)

- `dyna host list`: disk `ok`/`low`, `degraded` (3 failed probes), `box creation failed` (3 in a row), `agents`/`ci` switches, reservations, CI image failures.
- Engine journal: `UNIT=$(systemctl --user list-units 'dyna*' --no-pager --no-legend | awk '{print $1; exit}')` then `journalctl --user -u "$UNIT" --since -1h --no-pager`. Search for box ID (`lifecycle step BOX_ID:`), `pool NAME:`, or `git route: upstream request failed`.
- On the box's host: `podman ps -a --filter name=BOX_ID` and `systemctl --user status dyna-BOX_ID.slice`.

## 5. Act, cheapest first

| Action | When | Cost / gotcha |
|---|---|---|
| Wait | `stopped`, normal `waiting`, capacity pending, `lost` | none |
| Post | idle stall, failed turn, stuck question | one turn |
| `dyna session stop SESSION` | runaway loop or cancel model retry | drops in-flight turn |
| `dyna session set-profile SESSION PROFILE` | persistent terminal failures or move | starts new conversation; save old profile |
| `dyna session refresh SESSION` | misbehaving live box | container restart after turn/jobs/terminals; keeps volume |
| `dyna session replace-box SESSION --box BOX --host HOST` | stopped, failed or lost box moving hosts | fresh box (pushed work only); old workspace stays on old host |
| `dyna session restart SESSION` | failed or never-created pending box | deletes failed volume and unpushed work |
| `dyna session close SESSION` | finished or unrecoverable | closes whole subtree, no undo; check `dyna session responsibilities` and `dyna session move` first |
| `dyna room pause` | runaway spend | stops all boxes and inputs (including yours); run `dyna room resume` in the same turn or owner must resume |

## 6. Recover unpushed work from a lost box

Full transcripts live on the engine host at `<data>/rooms/<room>/transcripts/<session>/*.jsonl` (`systemctl --user cat "$UNIT"` gives `<data>`) and outlive the box. Replay in chronological file order onto a fresh branch: apply assistant `message.content` `toolCall` items for `write` (`path`, `content`) and `edit` (`path`, `edits: [{oldText, newText}]`), skipping any whose matching `toolResult` (`toolCallId == id`) has `isError: true`. Redo deterministic `bash` edits manually, push the branch, and report what could not be rebuilt.

## 7. File a Dyna bug

Report per `AGENTS.md` with room, session and box IDs, host, UTC window, event seqs, `cause`/`reason`/`error`, relevant journal lines, and actions tried with results.

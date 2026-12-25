---
name: dyna-admin
description: Root only. Use when a call is refused as the owner's, an approval request arrives, or room settings, GitHub writes, CI, hosts, profiles or accounts must change.
dyna-audience: root
---

# Room settings and approvals

Run owner commands (`dyna …`) through `bash` with `host` set to the engine host named in your prompt. They reach the owner socket directly and take effect with no approval. `ROOM` is your room's ID (`room_…`) from "This session". A refusal naming a method like `room.set` maps to `dyna room set`. Check `dyna COMMAND --help` for flags.

Commands that run directly in your own box without host exec are `dyna context show`, `dyna room log`, `dyna session list`, `dyna skill|package|mcp list`, `dyna op list|approve|deny`, and `dyna hostexec grant`. Everything else below uses the owner CLI on the engine host.

## Ownership

- **Yours**: settings of your own room. Change, verify, and include the change and undo command in your report.
- **Every room**: hosts, profiles, model accounts, global add-ons. Change when the owner asked, or when your room is blocked and one command undoes it, and report it. Otherwise ask the owner with `dyna question ask` and continue other work.
- **The owner's**: anything with no CLI or needing a secret (connecting accounts or keys, web search keys, devices/Connect, GitHub account token, Discord bot token). Ask the owner with the exact setting and value.

## Symptom to command

Read and save the current value before editing so you can undo it, then verify after.

| Symptom | Command | Read | Scope |
|---|---|---|---|
| GitHub write refused | `dyna room set ROOM --github-writes GROUPS@REPOS` | the refusal | yours |
| Owner timezone in input frames | `dyna owner timezone ZONE` (`""` clears) | `dyna owner timezone` | owner's |
| Add or drop a repo | `dyna room repo add\|remove ROOM owner/repo` (`--pr-events on` for all open PRs) | `dyna room repo list ROOM` | yours |
| `runs-on: dyna-*` queued | `dyna room repo ci owner/repo --on [--max N] [--hosts A,B]` | `dyna_room` | yours |
| Wrong placement host | `dyna room hosts ROOM --only [POOL,]HOST,…` | `dyna host list` | yours |
| Other rooms should send you something, such as complaints about a tool you look after | `dyna room set ROOM --wants TEXT` (`""` clears) | `dyna_room` | yours |
| Boxes wait on room cap | `dyna room limit ROOM --cpus N --mem SIZE` | `dyna room log` (`room.limits_changed`) | yours |
| Rename session branch | `dyna session set-branch SESSION BRANCH` | `dyna session list` | yours |
| Child needs a host | `dyna hostexec grant --host HOST --to SESSION --reason WHY` (in box) | `dyna host list` | yours |
| The owner wants another member, or one gone | `dyna council add --perspective "TEXT"` (`--session NAME` for an open one), `dyna council remove NAME` | `dyna session list` | yours, when the owner asks |
| Pin session account | `dyna session set-account SESSION ACCOUNT\|auto` | About panel (owner) | yours |
| Account scope, pref or runtime | `dyna account limit\|refresh\|recreate\|activate\|resume` | `dyna account list [--runtimes]` | every room |
| Disable or scope add-on | `dyna addon set KIND NAME [--room ROOM] --enabled\|--root-only on\|off` | `dyna skill\|package\|mcp list` | yours with `--room` |
| Host switches or quarantine | `dyna host set NAME --agents\|--ci on\|off --ci-scale 1-4 --clear-create-problem` | `dyna host list` | every room |
| Host room filter | `dyna host limit NAME --room ROOM` or `--all` | Settings > Hosts | every room |
| Profile model, ratings or cap | `dyna profile set NAME --FIELD VALUE` | `dyna profile show NAME` | every room |
| Discord server or channel map | `dyna room discord ROOM --server ID …` | `dyna room discord ROOM` | yours |
| Wrong GitHub commit identity | owner sets token on stdin | `dyna room github ROOM` | owner's |
| Pending approval request | `dyna op approve ID` / `dyna op deny ID --reason WHY` | `dyna op list ROOM` | yours |

Related skills cover add-ons (`dyna-extend`), services (`dyna-services`), node pools and hosts (`dyna-nodes`), images and compose (`dyna-images`), local harnesses (`dyna-local-proxy`), and stuck sessions (`dyna-diagnose`).

## Non-obvious rules

- **GitHub writes**: new rooms start with `issues,pulls,branches,projects,actions@*`. The flag replaces the whole setting, so keep every group and repo you want (`*` expands in `dyna_room`, so read the stored value from the refusal). Before adding someone else's repo to the room, replace `*` with your room's own repos because posts there read as the owner. Undo with the saved value or `--github-writes off`. `branches` opens every branch but the default, `main` and `master` to pushes and Actions runs, even a `prod` branch or a colleague's, so leave it off where that could ship something or touch someone else's work. Sessions then push only `<branch>` and `<branch>-<topic>`. Merges, deletes, approving reviews, releases and repo settings stay refused even with every group on.
- **GitHub identity**: attribution is the owner's choice. Do not change `room github ROOM`.
- **Room hosts, CI hosts and limits**: `dyna host list` prints each room's host rule at the bottom. `--only` replaces the whole rule (`--clear` removes it), while existing boxes stay put. `room repo ci --hosts` overrides CI runners only (`--hosts ''` clears it to follow the room). `room limit` requires both `--cpus` and `--mem` (`0` means unlimited).
- **Accounts and runtimes**: `ACCOUNT` takes a label or ID from `dyna account list` (use ID on duplicates). `dyna account list --runtimes` shows recorded activations (`published`, `target`, `held`), not a live health check. For any idle published provider runtime (including `agy` and `vibe`), `dyna account refresh ACCOUNT_ID [GENERATION --confirm]` reloads and resumes existing conversations while `dyna account recreate ACCOUNT_ID [GENERATION --confirm]` discards native conversations and starts fresh (also abandons a held refresh of that generation). A busy refresh preview shows the generation without checking conversations. Run `dyna account refresh ACCOUNT_ID GENERATION --confirm --wait 5m` independently of affected work to queue new dispatches on that runtime while running work finishes (maximum wait 60m). Timeout or disconnect before replacement releases the queue. Expired conversations start fresh and are counted in the result. `dyna account activate ACCOUNT [--confirm]` switches a provider's active account or recovers a held provider (`refresh` cannot recover a hold). `dyna account limit` keeps omitted flags (`--prefer` applies only to proxy providers without a runtime). `session set-account` cannot override an activated provider account and no CLI prints a session's choice, so set it only on sessions with none and undo with `auto`. Custom OpenAI-compatible servers added in Settings > Accounts use `custom-<name>/<model>`. Antigravity (`agy`/`google`) and Vibe (`vibe`/`mistral`, defaults `mistral-large-4-0`, `native`) run in isolated CLI runtimes. Sign-in import is owner-only.
- **Hosts**: `exec only` hosts cannot run agents or CI. Read the current `--ci-scale` (1 to 4) in `dyna host list` before changing it. `host limit` replaces the host's room list, which only Settings > Hosts shows, so ask the owner before editing a restricted host.
- **Discord**: undo a new mapping with `--remove`, or reapply the saved session and `--instructions-file`. Ask the owner before enabling `--channel ID --bots` (`--bots=false` undoes it).

## Decide approval requests

Requests arrive with a card and ID. Run `dyna op approve ID` or `dyna op deny ID --reason WHY` (the requester reads your reason). Pending requests expire after 24 hours, except host grants which wait until decided or the session closes.

You decide host grants when you are the nearest ancestor holding the host, plus global add-ons, room host rules and node pools unless `dyna_room` lists them under "Approvals the owner keeps".

- **Host grant**: approve a named host the task needs. Deny the engine host and `*` (full owner power) and run the owner command yourself.
- **Global add-on**: inspect the full skill, package source or MCP command. Deny room-only items ("add without `--global`"). Approve removals only when broken or replaced.
- **Room host rule**: check `dyna host list` that every named host exists, is healthy and has `agents on`.
- **Node pool**: read the whole script (runs on engine host, spends money). Approve only provider create/destroy/list scripts with bounded `max`, and report the pool and `max` to the owner.

After any change, retry the refused call or tell the waiting session it can retry, and include the change, reason, undo command and scope in your report.

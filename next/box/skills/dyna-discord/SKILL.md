---
name: dyna-discord
description: Use when answering Discord messages, configuring front sessions or policies, subscribing to server events, or syncing server structure.
---

# Discord in Dyna

One bot serves the machine. `dyna_discord` lists your room's server and channel mappings. The answering session and its ancestors can run `dyna discord` `send`, `read`, and `api METHOD PATH`, and read `policy`. `instructions` requires room root, while writing `policy` and running `check` require root or owner. Check `dyna discord --help` for flags.

## Message delivery and replies

- Only mentions (bot or its role), replies to the bot, or DMs wake you. Reactions and button clicks never reach Dyna, so only link buttons (`style: 5`) do anything. Use `dyna discord read CHANNEL` for unmentioned messages.
- With `--bots` on a channel mapping (`dyna_discord` shows it), other bots' mentions or replies arrive as outside text, never owner, capped at 10 turns/hour per bot. Replying can wake the other bot again.
- Your final text automatically replies to each channel's newest input of the turn.
- Calling `dyna discord send CHANNEL TEXT --reply-to ID` (or `dyna discord api POST /channels/CHANNEL/messages` with `message_reference`) marks that input answered, so final text goes only to remaining inputs. Omitting `--reply-to` causes a double reply when final text sends.
- Ending a turn with no final text while a child or job runs keeps the answer owed for the first later turn with text.
- Server inputs carry up to 20 recent messages (4,000 chars, bot's own cut to 300). DMs carry none.
- Final text and `dyna discord send` auto-split at 2,000 chars, preserve code fences, and ping users only (never roles or `@everyone`). Raw `dyna discord api` POSTs ping everything mentioned unless you pass `allowed_mentions` (for example `{"parse":["users"]}`).
- **Confinement**: DMs and server senders outside `front.team` get a confined turn limited to reading, answering, and editing or deleting your own messages in that channel (plus policy-allowed message delete or timeout on a server).

## Scope, errors and escalations

- A channel mapping can only call its channel, its channel's threads, and `/users/USER` (no `/guilds/…` paths). Threads of a mapped channel are in scope using the thread's ID as the channel.
- `forbidden` means Dyna refused scope or caller authority (check `dyna_discord` or ask your parent). HTTP 403 means Discord refused bot permissions or role hierarchy (owner fixes it in Server Settings).
- For destructive or irreversible Discord REST actions (`dyna discord api`), GET the current object first to save undo values. Kicks, deleted messages, channels and roles have no undo. Pass a `reason` on moderation calls.
- **Pass a question up**: post to your parent with the channel ID and message ID from the input frame, then relay the parent's reply yourself with `dyna discord send CHANNEL TEXT --reply-to ID`. A parent's `--reply-to` only settles the parent's deliveries and leaves the answering session's automatic reply owed, and a turn without Discord input sends nothing automatically.

## Front sessions and policy (root)

Public server traffic is outside text, so isolate the answering session in a cheap child of root on a PiG profile (`dyna room discord` refuses `agy` and `vibe` sessions) with no host grant and no goal (an idle session with an open goal triggers stall alerts). In a repo-backed room, children inherit the parent or default repo, so use a repo-free room when you need a repo-free front:

1. Start the child with `dyna session start --goal "Answer #channel" --profile PROFILE`. It prints the name Dyna gave it. Leave out `--done-when`, which would make the line a goal.
2. Point the mapping at it via `dyna room discord ROOM --server ID --session NAME` (`dyna-admin`), saving the previous session for undo. Closing the answering session falls back to root.
3. Shape behavior with `dyna discord instructions SESSION [TEXT]`. Read first with no text argument because writing replaces the owner's text too. Tool permissions update live.

Read the current policy with `dyna discord policy` before replacing the full YAML, and run `dyna discord check` to inspect setup problems. Only root or the owner can set it, and names must resolve uniquely:

```yaml
enabled: true
log: mod-log
front:
  team: [Maintainers] # Trusted senders; [] confines everyone except owner; omit for no server confinement
  timeout_max: 1h
  roles: [Contributors]
  delete: yes
  threads: no
  quiet: [Logs/*]
  answers: {per_member: 6/h, per_channel: 30/h}
```

An enabled policy caps non-root answering sessions only (root is uncapped). Over-budget answers start no turn and get at most one reaction per member per hour. Budgets reset on engine restart. Quiet channels, webhooks and AutoMod alerts start no turn. Optional `front.channels: [topic, slowmode, create]` grants only those chores. Only `enabled`, `log` and `front` are supported.

## Server events and server folder

Whole-server mappings emit `discord.member.joined|left`, `discord.channel.created|updated|deleted`, and `discord.role.*`. They wake nobody alone. Subscribe with `dyna subscription add --room ROOM --on discord.member.joined --wake SESSION` (`dyna subscription events` lists all). Names are outside text, leaves include kicks, and reconnects can drop events (`dyna discord check` reports drops).

For lasting structure (channels, roles, overwrites, standing messages and policy), manage the server as a folder with `dyna discord export`, `dyna discord plan`, and `dyna discord apply`. Read [folder.md](folder.md) first.

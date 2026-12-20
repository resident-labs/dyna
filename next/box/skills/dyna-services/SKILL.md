---
name: dyna-services
description: Root only. Use when a room needs an always-on container (relay, bot, endpoint), or to deploy, inspect, roll back or fix a service.
dyna-audience: root
---

# Room services

A service is an always-on container Dyna runs on one host for the room with no agent, box or `/box` mounts. Use a service only when it must run with no session open (relays, bots, webhook endpoints). Use a compose sidecar for session test dependencies (`dyna-images`) or `dyna subscription add` for scheduled or event-driven work.

All `dyna service` management commands use the owner CLI on the engine host (`dyna-admin`), with `ROOM` as your `room_…` ID. Calls return asynchronously. Check state with `dyna service list ROOM` and `dyna service show ROOM NAME` (deploy completes when state is `running`, reason is empty, and `running` equals `generation`).

## Declare or change a service

`dyna service set ROOM --file F` replaces the entire declaration. Omitted fields revert to defaults, omitted secrets lose their stored values, and **unknown JSON fields are silently ignored**. Because `show` does not print the declaration, keep the file at `/box/shared/services/NAME.json` and pass the engine host's shared path to `--file`.

```json
{
  "name": "relay",
  "image": "ghcr.io/owner/relay@sha256:<64 hex digits>",
  "command": ["relay", "--listen", ":8443"],
  "ports": ["8443"],
  "env": {"LOG_LEVEL": "info"},
  "secrets": ["RELAY_TOKEN"],
  "data": "/var/lib/relay",
  "cpus": 0.5,
  "memory": "256MiB",
  "health": ["relay", "--check"]
}
```

| Field | Rule (default) |
|---|---|
| `name` | 1–40 chars of `[a-z0-9-]`, starts with letter (required) |
| `image` | digest-pinned registry ref (`@sha256:…`, bare tags refused) or room image with an empty `service-only` file (`dyna-images`) (required) |
| `command`, `ports` | replaces image CMD; `PORT`, `PORT/udp` or `HOSTPORT:PORT/tcp` published on all host addresses |
| `env`, `secrets` | plain env and secret names set separately (no `DYNA_` prefix) |
| `data` | absolute mount path without space `: , " % \ $ =`, persists across restarts, updates and rollbacks |
| `cpus`, `memory`, `disk` | `0.25`–`8` step `0.25` (`1`), `64MiB`–`16GiB` (`512MiB`), disk accounting up to `100GiB` (`1GiB`, not a quota) |
| `host`, `restart`, `health` | optional room-allowed host; `always` or `on-failure` (`always`); update gate command (10s active) |
| `feed`, `senders` | `feed: true` mounts `DYNA_FEED_SOCKET`; `senders` lists sessions allowed to call `dyna service send` (default root only) |

**Runtime and cost invariants**: root filesystem is read-only (writes go only to `data` and a 64 MiB `/tmp`), and the container has its own network namespace with no access to host loopback. Services reserve full CPU and memory on their host (boxes lose 4× its CPU and 1.5× its memory), count against room limits, and are capped at 25% of a host's CPU and memory. Stopped services keep reservations until removed. Undo a `set` by re-applying the prior file and re-setting any dropped secret.

## Secrets, deploys, logs and alerts

Declare secret names first, then pipe values on the engine host so they stay out of transcripts (owner sets owner-held tokens):
`openssl rand -hex 32 | dyna service secret set ROOM NAME RELAY_TOKEN`
Missing secrets hold the service at `secret_missing`, and setting a value redeploys it.

- **Deploy / rollback**: for a room image, run `dyna image save` then `dyna service update ROOM NAME`. For a registry image, update the digest and run `set`. Updates wait up to 2m for `health` and auto-rollback to `running` with reason `rolled_back` on failure. `dyna service rollback ROOM NAME` restores the previous image with the current declaration.
- **Control**: `restart` clears `crash_loop` (not `failed`). `stop`/`start` toggle the unit (`set`, `update` and `rollback` leave a stopped service stopped). Engine restarts leave services running. Services never migrate hosts (moving requires `remove` and `set`, losing `data`).
- **Logs and alerts**: `dyna service logs ROOM NAME [--lines 1..2000] [--since 1h]` (default 200). **Log lines are not masked**, so never quote secrets. Subscribe to failures with `dyna subscription add --room ROOM --on service.failed --wake root` (auto-added for `feed: true`). Check history in `dyna room log` (`service.changed`, `service.failed`, `service.message`, `service.sent`).

## Feed services (`feed: true`)

Mounted at `DYNA_FEED_SOCKET=/run/dyna-feed/feed.sock` (no token, socket is identity):
- **Inbound**: `POST /v1/messages` `{id, author, text, data?}` (`text` <=16 KiB, 60/min, deduped by `id`) emits `service.message` (wakes nobody alone). Route with `dyna subscription add --room ROOM --on service.message --where service=NAME --wake SESSION` (delivered as `From service NAME` in `<outside>`).
- **Outbound**: allowed `senders` run `dyna service send SERVICE TO [TEXT]` (pass `--room ROOM` on owner socket). The service long-polls `GET /v1/outbox?wait=25s` (<=1m, returns 200 `{"messages":[...]}` up to 20, empty array on timeout, never 204) and acks each with `POST /v1/outbox/{id}`.

## Troubleshooting and ownership

| State / reason | Cause and fix |
|---|---|
| pending `cpu`, `memory`, `disk`, `room-limit` | host or room capacity full (`dyna-nodes`, `dyna-admin`) |
| pending `room-host` | no eligible host (never engine host, pool node or exec-only; check room rule) |
| pending `service_host` | host lacks linger, quadlet generator or pasta (`show` names it) |
| `port_taken` / `port_privileged` / `port_in_use` | another service uses port / below `ip_unprivileged_port_start` / external host process holds port |
| failed `image_build`, `image_pull`, `start_failed` | inspect `show` and `logs`, fix, then `set`, `update`, `start` or `rollback` (`restart` won't clear `failed`) |
| crashing `crash_loop` | 5 restarts in 10m — inspect `logs`, fix, then `restart` |
| `unreachable` | host is down and will recover when the host returns |

Declaring, updating, restarting and reading your room's services is yours. Ask the owner before running `dyna service remove ROOM NAME` (deletes the data volume and secrets with no undo) or changing host setup (linger, firewall, unprivileged port start).

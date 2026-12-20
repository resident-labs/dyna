---
name: dyna-nodes
description: Root only. Use when boxes wait on pool-node or pool-failed, capacity is exhausted, or adding or removing a host, node pool or GPU machine.
dyna-audience: root
---

# Hosts, node pools and GPU machines

Boxes and CI runners run on SSH hosts. Add hosts manually or via a node pool script that rents machines on demand for rooms whose host rule names the pool. All `dyna` commands below use the owner CLI on the engine host (`dyna-admin`).

## Pool waiting states

Check `boxReason` in `dyna session list ROOM --json` (omit `ROOM` only inside a box). `cpu`, `memory`, `disk`, `gpu` and `no-gpu` indicate exhausted capacity:
- `pool-node`: pool is creating a node (up to 15m) or at `--max`. Check `dyna pool list` and close idle sessions or ask the owner to raise `--max`.
- `pool-failed`: creation failed (retries after 1m, doubling to 1h). Check `dyna pool list` and the engine journal (`pool NAME:` lines).

## Pool script contract

Executable starting with `#!`, <=64 KiB, answering three subcommands:
- `create NAME SIZE`: wait for SSH within 15m, print only `{"ssh": "user@host"}` or `{"ssh": "user@host:port"}` on stdout.
- `destroy NAME`: exit 0 even when `NAME` is already gone (5m timeout).
- `list`: print a JSON array of active `NAME`s matching `<pool>-<8 hex>` (5m timeout).

Runs on the engine host in a private copy folder with only `PATH`, `HOME`, `USER`, `LANG` and `XDG_RUNTIME_DIR` set, so use absolute paths for helpers and credentials. Stderr tail on non-zero exit goes into notices and `dyna pool list`. A node must satisfy `SIZE`'s disk request (`dyna-images`) above the host floor (max of 20 GiB or 10% of disk) plus all host prerequisites below, or Dyna destroys it as failed.

```bash
#!/usr/bin/env bash
set -euo pipefail
case "$1" in
  create)
    case "$3" in agent|small) plan=s ;; medium) plan=m ;; *) plan=l ;; esac
    ip=$(rent create "$2" --plan "$plan" --image dyna-node --output ip)
    for _ in $(seq 1 60); do nc -z "$ip" 22 2>/dev/null && break; sleep 5; done
    printf '{"ssh": "dyna@%s"}\n' "$ip" ;;
  destroy) rent delete "$2" --if-exists ;;
  list) rent list --output names | grep '^boats-' | jq -R . | jq -s . ;;
esac
```

Test on the engine host from `/tmp` with bare env before adding:
`env -i PATH=$PATH HOME=$HOME USER=$USER LANG=$LANG XDG_RUNTIME_DIR=$XDG_RUNTIME_DIR /path/to/boats.sh create|list|destroy ...`

## Add, bind and retire a pool

```bash
dyna pool add boats --script ./boats.sh --max 6 --per-session   # or --idle 30m for shared nodes
dyna room hosts ROOM --only boats                                # at most one pool + non-pool hosts
dyna pool list
```

- `--max` includes nodes being created. `--per-session` holds a node while its session is open, dormant included. Shared nodes go after `--idle` (default `30m`, reset by engine restart). Only the owner edits pool settings later (Settings > Pools). Updating a script means removing and re-adding the pool at 0 nodes.
- Save the room's current rule from `dyna host list` before running `dyna room hosts`. Undo by restoring `--only OLD_LIST` (or `--clear`), then `dyna pool remove boats` once `dyna pool list` shows 0 nodes.
- Every 10m Dyna reconciles `list`: unknown nodes are reported once and never auto-destroyed (verify and destroy manually). Nodes missing from `list` become lost hosts — if gone for good, run `dyna host remove NODE --discard-boxes` and `dyna session restart` each printed session.

## Add and remove a host by hand

```bash
dyna host add NAME --ssh user@address --owner-only-admin         # optional --room ROOM (default: all rooms)
dyna host list
```

`--ssh` takes no port. `--owner-only-admin` is required for compute hosts. For host-exec only, pass `--agents off --ci off` instead (`exec only`, cannot be enabled for agents/CI later). Without FUSE, a compute host serves CI only.

**Compute host prerequisites**: plain `ssh user@address` via `authorized_keys` (no forced command, host key accepted on first contact), bash, `pgrep`, same CPU arch as engine host, cgroup v2 (`cpu`/`memory`/`pids` delegated to user systemd), rootless Podman 5+ (systemd cgroup manager), `git`, `curl`, OpenSSH stream-local forwarding, FUSE with `user_allow_other` in `/etc/fuse.conf`, same absolute `--host-data` path (`pgrep -af -- --host-data` on engine host), >4 GiB RAM and 25 GiB free disk.

**Remove**: drain first (`dyna host set NAME --agents off --ci off`), drop from room rules, move services (`dyna-services`), and wait for runs (host-exec clears by timeout + 40s), then `dyna host remove NAME`. `--discard-boxes` is only for permanently lost hosts (discards unpushed work and bypasses boxes only). Leftover CI files on disk use mapped IDs (`podman unshare rm -rf PATH`).

## GPU hosts

GPU requests never trigger pool creation. Add a GPU host manually, install `nvidia-container-toolkit`, back up any existing `/etc/cdi/nvidia.yaml`, and run `sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml` (re-run after driver or card changes). Verify via `nvidia-ctk cdi list`, Settings > Hosts (within 5m), and a test session with `--gpu`.

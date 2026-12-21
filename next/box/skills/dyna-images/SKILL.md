---
name: dyna-images
description: Use when a box lacks a tool or needs root (apt, sudo), or a child needs a larger box, GPU, custom image or sidecar database.
---

# Box tools, images, sizes and sidecars

Boxes run as `node` (uid 1000) with no root or `sudo`, so `apt-get install` and writes to `/usr` or `/opt` fail by design. Every session in the room shares the room's box image. Compose files let one child pick a different image or run sidecars beside its box.

## One-off tool for this task

The box can reach the public internet. For Python packages, use a virtual environment because Debian manages the system Python. Run `python3 -m venv /tmp/venv`, then `/tmp/venv/bin/pip install PACKAGE` and use `/tmp/venv/bin/python` to run your code.

Install other tools under `$HOME` (`/box/home`) via a release tarball or extracted `.deb`s under `~/pkgs`. Files under `/box` survive `dyna session refresh` and image updates, but are lost on `dyna session restart` and stay private to your box. When the room will reuse the tool, update the room image.

## Room box image

Ask your parent first because the whole room gets the change (root decides itself). Commands: `dyna image list|show|save|remove`.

1. **Save undo first**: run `dyna image show NAME` (prints a summary line, `files:` line, then the Containerfile). Extra context files are not printed, so keep the folder you save from as your undo.
2. **Write the Containerfile**: every stage must start `ARG DYNA_BASE` and `FROM ${DYNA_BASE}` (any other `FROM` is refused):
   ```dockerfile
   ARG DYNA_BASE
   FROM ${DYNA_BASE}
   USER root
   RUN apt-get update && apt-get install -y --no-install-recommends postgresql-client && rm -rf /var/lib/apt/lists/*
   USER node
   ```
   - Base already includes git, Node, Python 3 with pip and venv, `build-essential`, `sccache`, `rg`, `fd`, `jq`, `sqlite3`, `shellcheck`, `rsync`, `wget`, `zip`, `zstd`, `tree`, `lsof`, `dig` and `nc`.
   - Install outside `/box` because the box volume mounts over `/box`. For Rust, run `rustup-init -y --no-modify-path` with `CARGO_HOME=/usr/local/cargo`, set `ENV RUSTUP_HOME=/usr/local/rustup PATH=/usr/local/cargo/bin:$PATH`, and `chown -R node:node` both (boxes bind `CARGO_HOME` to the host cache).
   - Limits: name uses `[a-z0-9_.-]`, symlinks are dropped, folder packs to <=3 MiB, room caps at 16 images / 128 MiB. Optional folder files: `box-needs` (`nested-containers` or `kvm` — placement does not filter for these devices, so restrict room hosts first via `dyna-admin`) and `size` (default box size).
3. **Save, test and roll out**: `dyna image save NAME ./dir`. Push your branch first, then test on a small child or `dyna session refresh SESSION` (first build per host takes minutes, and a broken image fails box start and requires parent `dyna session restart`, which discards the volume). Root rolls out to the room with `dyna session refresh --room ROOM`. Undo by re-saving the old folder and refreshing.

**Keep one box image per room.** With 2 or more box images, any box without a compose `build` (including root, which never uses compose) fails with "the room has several images, so a compose file must choose one". Put an empty `service-only` file in service-only image folders so they don't count here. `dyna image remove NAME` on the last box image returns to base. CI runner images (`ci-runner`) are in `dyna-ci`.

## Box sizes and GPUs

Pass `--size SIZE` and `--gpu GIB` to `dyna session start`. `dyna session set-size SESSION SIZE` shrinks a box (admission counts it at once, and container CPU/memory limits take effect at the box's next start), while growing requires a new session. Without `--size`, root's child gets `small` and other children get `agent` (unless the image has a `size` file).

| Size | CPUs | Mem reserved | Mem limit | Disk request |
|---|---:|---:|---:|---:|
| `agent` | 1 | 2 GiB | 3 GiB | 5 GiB |
| `small` | 2 | 4 GiB | 6 GiB | 10 GiB |
| `medium` | 4 | 8 GiB | 12 GiB | 20 GiB |
| `large` | 8 | 16 GiB | 24 GiB | 40 GiB |
| `xlarge` | 16 | 32 GiB | 48 GiB | 80 GiB |

## Compose files (sidecars and per-child images)

Pass `--compose NAME` to `dyna session start` (defaults to `default` if present, and root never uses compose). Resolution order wins whole with no merging: `.dyna/compose/NAME.yaml` on the repo's default branch (must be merged, as branch-local edits are ignored) -> room compose folder (owner) -> global compose folder (owner). Run `dyna session compose-list [--repo OWNER/REPO]` to see available names, levels and validation errors.

```yaml
services:
  agent:                 # required service name for the child box
    build: rust          # room image from `dyna image list`; omit in a single-image room
    environment: { DATABASE_URL: postgres://postgres:dev@db:5432/postgres }
    depends_on: { db: { condition: service_healthy } }
  db:
    image: postgres:16-alpine
    environment: { POSTGRES_PASSWORD: dev }
    volumes: [pgdata:/var/lib/postgresql/data]
    healthcheck: { test: ["CMD-SHELL", "pg_isready -U postgres"], interval: 2s, retries: 20 }
    mem_limit: 1g
volumes: { pgdata: }
```

- **Strict schema** (unknown keys refused): top level allows `services`, `volumes` (names only). `agent` allows `build`, `environment`, `volumes`, `depends_on`. Sidecars add `image`, `command`, `healthcheck` (`test`, `interval`, `timeout`, `retries`, `start_period`), `cpus`, `mem_limit`, `pids_limit`. Nothing may depend on `agent`.
- Values are literal (`$VAR` refused, `$$` escapes `$`, Dyna vars like `HOME`/`CARGO_HOME` refused). Max 64 KiB and 16 services.
- Sidecars pull public images without auth (prefer `image` over `build` to avoid adding a second box image), share the box's CPU/mem limits (no sidecar may exceed session size), are reachable at `127.0.0.1` and by service name, wait up to 2m for healthchecks, stop/sleep with the box, and only restart on `dyna session refresh`.
- Editing sidecars or `build` recreates every container on next start (only named volumes persist, and `dyna session restart` and `close` delete them). Deleting or breaking the file on the default branch blocks restarts for sessions pinned to that compose name.

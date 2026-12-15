# Run the M1 engine

Build the binary. PiG, the agent harness, is part of it, so there is nothing else to build.

From the repository root, with Go, Node and npm installed:

```sh
mkdir -p "$HOME/dyna-m1/bin"
(cd next && go build -o "$HOME/dyna-m1/bin/dyna" ./cmd/dyna)
```

Build and test on the configured build node.

Create `$HOME/dyna-m1/profiles.json` with a profile for the model allowed by
the owner's proxy sign-in. For example:

```json
{
  "example": {
    "provider": "anthropic",
    "model": "claude-opus-5-5",
    "allowedModels": ["claude-opus-5-5"],
    "thinking": "xhigh"
  }
}
```

For a text-only model, add `"images": false` to its profile. Omit it for models that accept images. Boxes read these settings at start; refresh running sessions after adding or changing a text-only profile.

Start the engine. Use an absolute path on the host for `--host-data`. The
host check creates this directory.

```sh
"$HOME/dyna-m1/bin/dyna" engine \
  --data "$HOME/dyna-m1/data" \
  --profiles "$HOME/dyna-m1/profiles.json" \
  --host-data /absolute/path/on/the/host
```

In another terminal, register the host and create a room. Replace the example
SSH address with the owner's host.

```sh
dyna host add hermeslab --ssh user@host --owner-only-admin
dyna room create example
```

Use the returned room ID in `dyna session start --room ID --name worker
--profile example --goal '...' --brief '...'`. Read its events with
`dyna room log ID --follow`. The box can run `dyna post 'message'` without
a room flag; its socket identifies its room. Close the session with
`dyna session close SESSION_ID`.

M1 does not upgrade a running box across engine versions. Close all boxes
before an engine upgrade. The proxy must already have a valid sign-in in its
auth directory.

## Trial deployment and fix forward

Run `next/scripts/deploy-trial.sh --dry-run` on the trial host to build and
check the pair without installing it. The script accepts `--prefix`, `--node-bin`,
`--socket`, `--unit`, `--web-url`, `--web-host`, `--data`, `--host-data` and
`--stage-wait` for other installations. `--stage-wait` is seconds from 0 to 1200,
defaulting to 1200. Paths are configuration, not derived from a systemd ExecStart
or a particular machine's name.

To deploy, SSH to the trial host and run the script from a clean checkout of
the commit you want. It needs Go and the Node in `--node-bin` on that host, and
it restarts the trial's user service:

```sh
git fetch origin && git checkout --detach origin/main
next/scripts/deploy-trial.sh
```

To limit box smoke to approved sessions, set `DEPLOY_SMOKE_ONLY` to a
comma-separated list of exact session IDs. `DEPLOY_SMOKE_SKIP` exclusions
still apply. If none qualifies, smoke times out without picking another box.
Keep the same allow-list on any finish-only retry.

### Planned provider runtime upgrade

A normal deploy reattaches to running provider generations. If the new release
requires a different runtime major, that deploy stops before installation and
asks for `--runtime-upgrade`. Only use this for an approved breaking change.
Every active provider gets a fresh native conversation on the same account.
On the next real input, each eligible session or named workflow agent gets a
private summary of settled work, not the old native context or a replay of
pending requests. The preview reports the affected counts and existing pauses.

```sh
next/scripts/deploy-trial.sh --runtime-upgrade --dry-run
next/scripts/deploy-trial.sh --runtime-upgrade --quiet-wait 300
```

The dry run builds and previews once, without staging to hosts or changing
the engine. The real deploy builds and stages first. `--quiet-wait` allows
0–1800 seconds (default 0) for outstanding work to drain. Only a busy preview
(exit 75) is retried. Close box terminals and let local jobs finish. Resolve
any unstable provider, failed identity check or incompatible workflow before
retrying. Host jobs and pending session inputs stay in place. At least one
room must be unpaused before the upgrade so box lifecycle smoke can run after
it. The deploy won't lift a preexisting pause. Use the service's actual
`--host-data` path. Preflight, preview and preparation check provider scratch
there. Startup rechecks before removing old pins. If an interrupted replacement
already owns scratch, cleanup can free that space before the next launch.

On a versioned engine, the owner socket fences dispatch, workflow starts and
claims for up to 90 seconds. New inputs can queue. The fence expires if the
deploy goes away and does not change the room pause set. The old service must
stop cleanly before expiry. The staged executable checks the shutdown and
writes its plan under the exclusive store lock without migrating the database.
A failure before the executable swap restarts the old service if needed. An
uncommitted plan from a previous attempt can be replaced after a fresh preview.

**One-time bootstrap from major 0.** If a store already has provider pins and
predates schema 161, first upgrade it to the last unversioned engine at schema
161. Older supported stores without pins can still upgrade normally.

The unversioned service has no admission fence. Supply
`--bootstrap-operator /absolute/path/to/operator` on the real
upgrade. This is a separately reviewed, host-local program with an approved
source build, target build, store identity, room set and time window. Exclude
concurrent room, workflow and account administration, including starting
terminals, for the whole operation. No live workflow, even an idle inbox, may
remain at shutdown. The operator, not the migration, owns the temporary pauses.

* After host staging and preflight, `operator prepare` records the pauses it
  adds in private durable state. It leaves previously paused rooms alone and
  must unwind its own partial failure. Only then does the drain wait begin.
  Both preview and fence must match the exact fingerprint it prints to stdout.
* The fingerprint is lowercase SHA-256 over UTF-8 lines `store_id`,
  `build:started_at`, activation revision and room hash, each ending in LF.
  The room hash is lowercase SHA-256 over `"id":paused_at:seq` lines in ID
  order, also LF-terminated. Times are integer milliseconds. `seq` is the
  last pause or resume event sequence, zero if absent. Both operator calls
  receive `DYNA_UPGRADE_TO` and, if stamped, `DYNA_UPGRADE_FROM` as full commit
  IDs. Otherwise the operator must know the source from its own locked plan.
* On a pre-swap abort, `operator resume` waits for the old owner socket and
  verifies the original store, schema and build and that no upgrade committed.
  A provider generation change during the drain invalidates the upgrade but
  must not prevent the operator from releasing its pauses.
* After a successful swap, `operator resume` runs after the new owner socket,
  web checks and all replacement receipts verify, before box smoke. In both
  cases it must release only its own unchanged pauses and tolerate a repeated
  call. Never resume on an ambiguous result.

After the swap, **fix forward**. Before migration the exact target commits its
plan durably. It stops one generation and confirms its removal before starting
its successor. On restart the same executable finishes an interrupted upgrade
before opening sockets. Leave its files and private pending deployment record
in place. To finish an interrupted post-swap deployment, use the same checkout,
installation options and bootstrap operator (if used), with
`next/scripts/deploy-trial.sh --finish-runtime-upgrade`. This checks the
installed binary, verifies the new provider receipts, resumes as appropriate,
runs smoke checks and marks the tree deployed without rebuilding or swapping.
The engine checks each successor before admitting ordinary work, recording
its verification receipt in the same commit as the installation. Release can
therefore continue after a subsequent account switch. Without that exact
receipt the deploy cannot resume rooms or mark the build deployed.

### Host binary staging

Before restarting the engine, deploy runs an independent user unit to stage the
new executable on the ready, non-exec-only hosts in a read-only snapshot. The
snapshot is taken before compression or transfers. The helper does not open the
engine store, migrate it or take its lock. On first install or before schema v148
there is no registration ledger, so the helper stages nothing. The new engine's
ordinary installation path handles these hosts and any added or made ready later.

Before each attempt, including the first, the helper checks the same store,
open registration, name and SSH route. A host that is no longer ready for compute
or whose route is known to have been exec-only is skipped, not retried. Reusing
the same name and route does not transfer an old attempt to a new registration.

**Do not change host roles, remove or reuse hosts, or retarget SSH routes while
staging is in flight.** The read-only check cannot revoke a transfer already
underway. Wait for all affected `dyna-stage-*` units to finish, including older
helpers still running after a deploy. The deploy wait cap is not that boundary.

A host that already has the exact uncompressed SHA receives no payload. A cold
host must decode a small canary: working zstd is preferred, with gzip as the
existing-host fallback. Neither tool gives a typed failure instead of publishing
an unverified executable. The engine and helper share the same content-addressed,
checksum-verified, atomic staging primitive. Staging never switches `current` or
starts new agents; the new engine activates its own checksum later.

Deploy waits at most 20 minutes, logs per-host elapsed times and lists missed
hosts. At the cap it restarts while a still-active unit continues for up to 24 hours.
An inactive helper is reported as incomplete, not as continuing. The
helper executable and reports live under `<prefix>/staging/<binary-sha>/`, outside
the pruned build `stage/` tree. `pending`, `done` and `staging.log` record its
progress. Keep that artifact while its unit is alive; these retained artifacts are
not automatically pruned by deploy. Multiple engine subscribers share one host
transfer. An independent helper and the new engine may both copy the same SHA
after the wait cap; this accepted duplicate traffic has no interprocess lease,
and private verified temporary files prevent partial publication or an older
stager changing the active version.

Activation is a separate locked swap. An old, unconfirmed activation can briefly
move the host's `current` link backward; the next good host survey repairs it to
the running engine's checksum. Binary-using containers instead bind their exact
SHA directory read-only at `/opt/dyna/bin/current`, so a later host-link change
cannot change the executable they launch. An older or missing pin uses the
existing stale-layout refresh path at a normal idle restart or wake, not during
a turn. That recreation keeps `/box`, not the disposable container layer.

Existing host maintenance retains the wanted SHA, the two most recently published
other binary objects and every SHA referenced by any actual container mount,
including stopped and legacy containers. Empty failed-stage directories are not
published rollback objects. Reference-producing container creation and the final
fresh inventory/deletion pass share the activation lock. An incomplete or uncertain
container inventory deletes nothing that pass. This cache retention does not
enable a trial engine/store rollback.

The current trial installation uses these explicit paths:

| Purpose | Path | Configuration |
| --- | --- | --- |
| Engine data | `/home/pip/.local/share/dyna-next` | `--data` (default `$HOME/.local/share/dyna-next`) |
| Host data | `/home/pip/.local/share/dyna-next-host` | `--host-data` (default `$HOME/.local/share/dyna-next-host`) |
| Engine runtime | `/run/user/1001/dyna-next` | `XDG_RUNTIME_DIR`; deploy's default owner socket lives here |
| Installed binary | `/home/pip/.local/opt/dyna-next/bin/dyna` | `--prefix` (default `$HOME/.local/opt/dyna-next`) |

Staging uses a separate private SSH runtime directory under `XDG_RUNTIME_DIR`
(or `/run/user/$(id -u)`), so an engine restart does not close its SSH masters.
The hidden `stage-host-binaries` helper accepts absolute `--data`, `--host-data`,
`--runtime` and `--report-dir` paths when invoked directly. Match the engine's
actual data and host-data configuration on either side of an engine relocation.
This does not move the engine, change host identity, or change any node's network.
Service-active and web-200 checks still run after restart.

The trial never rolls back. Fix failures forward on main. An older binary
cannot open a store after a schema step.

---
name: dyna-ci
description: Use when writing, debugging or speeding up a GitHub Actions workflow on Dyna runners, or when CI runs look stuck.
---

# GitHub Actions on Dyna runners

Dyna runs one ephemeral container per job on hosts with CI enabled. `dyna_room` lists served repositories and any per-repo host override under "Dyna CI runners". Without an override, runners follow `room hosts ROOM --only`. Enabling runners, caps and hosts is root's (`dyna-admin`).

## Route jobs safely

`runs-on` takes a single label, never an array with `self-hosted`: `dyna-small` (2 CPUs, 4 GiB), `dyna-medium` (4, 8 GiB), `dyna-large` (8, 16 GiB) or `dyna-xlarge` (16, 32 GiB). Before any step (including `always()` and pre steps), the runner refuses jobs from another repo and every event except `push`, `workflow_dispatch` and same-repo `pull_request` ("Set up runner" logs why). Route fork PRs to GitHub and never build PR code under `pull_request_target`. Runners stop at 6 hours, so keep `timeout-minutes` well under 360.

While the pool serves a repo, Dyna renews repo variable `DYNA_CI_POOL_UNTIL` every 5 minutes to 15 minutes ahead. Gate jobs with `needs: route` and `runs-on: ${{ needs.route.outputs.runner }}`:

```yaml
  route:
    runs-on: ubuntu-latest
    outputs:
      runner: ${{ steps.pick.outputs.runner }}
    steps:
      - id: pick
        env:
          LEASE: ${{ vars.DYNA_CI_POOL_UNTIL }}
          SERVED: >-
            ${{ github.event_name == 'push' || github.event_name == 'workflow_dispatch' ||
            (github.event_name == 'pull_request' && github.event.pull_request.head.repo.full_name == github.repository) }}
        run: |
          [ "$SERVED" = true ] && [ "${LEASE:-0}" -gt "$(date +%s)" ] && r=dyna-medium || r=ubuntu-latest
          echo "runner=$r" >> "$GITHUB_OUTPUT"
```

If the pool dies after routing, jobs wait up to 24 hours. Copy `pool-watch.py` from this skill folder to `.github/` and add this job with no `name:` (cancels after 20 minutes without progress and two checks 3 minutes apart with no active pool job):

```yaml
  pool-watch:
    needs: route
    if: startsWith(needs.route.outputs.runner, 'dyna-')
    runs-on: ubuntu-latest
    timeout-minutes: 360
    permissions: { actions: write, contents: read }
    steps:
      - uses: actions/checkout@v4
      - env: { GH_TOKEN: ${{ github.token }} }
        run: python3 .github/pool-watch.py
```

## Runner environment and caches

- Runs as user 1001 on a read-only root (`apt-get` and `sudo` fail). Ubuntu 24.04 with `build-essential`, `git`, `curl`, `jq`, `python3` (no Go, Node or Rust, so use setup actions).
- `$HOME` (with checkout) and `/tmp` are tmpfs, each capped at 3/4 of runner memory and counted against it.
- `/build` (`DYNA_CI_BUILD`) persists per host slot with `cargo` mounted at `CARGO_HOME` and `target` at `CARGO_TARGET_DIR` (matching boxes). Switching repos clears the slot. Exceeding its cap (40–80 GiB) drops `target`, then everything. `DYNA_CI_CACHE` is the host's read-only box cache (excludes `/build`).
- `/keep` (`DYNA_CI_KEEP`) is writable across concurrent same-repo jobs on that host (20 GiB cap, reclaimed on low disk, cold on other hosts). Key entries by input hash and write temp files inside `/keep` before `mv`.
- Network is HTTPS-only via `https_proxy` to public port 443. Plain HTTP, `git@github.com:` SSH remotes, other ports, LAN addresses and proxy-ignoring tools fail.

## Speed up Rust builds

`RUSTC_WRAPPER=sccache` is set and shared with boxes (empty opts out, and cache errors fall back to compiling). Set `CARGO_INCREMENTAL=0` or add `[profile.ci]` (`inherits = "dev"`, `debug = 0`, `incremental = false`) and run `cargo test --profile ci`. Do not override `CARGO_HOME`, `CARGO_TARGET_DIR` or extra `CARGO_*` vars like `CARGO_TERM_COLOR` because they bust sccache keys. On GitHub-hosted runners only, add `Swatinem/rust-cache@v2` with `if: runner.environment == 'github-hosted'`. Skip `actions/cache` for `target` on Dyna.

## Custom `ci-runner` room image

Ask your parent first because it applies to every repo in the room and PRs cannot alter it. Start from `ARG DYNA_CI_BASE` and `FROM ${DYNA_CI_BASE}`, install packages as `USER root`, and end with `USER 1001:1001` (Dyna still enforces user, entrypoint, read-only root and network). Save the old folder first because `dyna image show ci-runner` lists filenames without extra file contents, then run `dyna image save ci-runner ./dir`. Build errors fall back to the shared image (root checks `dyna host list` via `dyna-admin`). Undo by re-saving the old folder or `dyna image remove ci-runner`.

## Inspect and debug stuck runs

Use `gh` with `-R owner/repo`: `gh run list -R owner/repo`, job step status with `gh run view RUN -R owner/repo`, and finished logs with `gh run view --job JOB -R owner/repo --log` (running jobs have no logs, and if logs show `UNKNOWN STEP`, check `gh api repos/owner/repo/actions/runs/RUN/jobs`). `gh workflow run`, `gh run rerun` and `gh run cancel` need `actions` writes.

Triage stuck runs in order: queued run with no jobs (GitHub hasn't expanded it) -> `ubuntu-latest` / GitHub Actions runner (not Dyna) -> incident on `https://www.githubstatus.com` (wait) -> repo absent from "Dyna CI runners" -> other pool jobs running for the repo (busy pool, wait) -> dead pool (after `pool-watch` or you cancel, wait past `DYNA_CI_POOL_UNTIL` and rerun to route to GitHub, then report run ID, label and wait, and root checks `dyna-diagnose`).

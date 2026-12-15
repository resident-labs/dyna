---
name: dyna-ci
description: Use when you write, debug or speed up a GitHub Actions workflow, or its runs look stuck.
---

# Run GitHub Actions on Dyna's runners

Dyna runs one container per job, sized by `runs-on`, on a host with CI on. dyna_room's "Dyna CI runners" line lists
served repositories and any repository host override. Without an override, runners follow `room hosts ROOM --only`,
as boxes do. Turning runners on or off, setting their maximum, and picking hosts are root's (dyna-admin); other
sessions ask their parent.

## Route a job

`runs-on` names one label alone, not an array with `self-hosted`: `dyna-small` (2 CPUs, 4 GiB), `dyna-medium`
(4, 8 GiB), `dyna-large` (8, 16 GiB) or `dyna-xlarge` (16, 32 GiB). Before any step, `always()` and action pre
steps included, the runner refuses a job from another repository and any event but `push`, `workflow_dispatch` and
a `pull_request` from the same repository; its "Set up runner" log says why. So fork PRs go to GitHub, and PR code
is never built under `pull_request_target`. A runner ends after 6 hours: keep `timeout-minutes` well under 360.

While the pool serves the repository, the engine keeps its variable `DYNA_CI_POOL_UNTIL` at a Unix time 15 minutes
ahead, renewed every 5 minutes. This job, under `jobs:`, sends the events the runner refuses (fork PRs, `schedule`,
`workflow_run`, `pull_request_target` and the rest), and every job while the pool is down, to GitHub; a job then
sets `needs: route` and `runs-on: ${{ needs.route.outputs.runner }}`:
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
The route is fixed once picked: if the pool dies after that, its jobs wait for a runner, up to GitHub's 24 hours.
Copy `pool-watch.py` from this skill to `.github/` and add this job with no `name:`. It cancels after 20 minutes
without progress and two looks 3 minutes apart finding no repository pool job running or just finished.
```yaml
  pool-watch:
    needs: route
    if: startsWith(needs.route.outputs.runner, 'dyna-')
    runs-on: ubuntu-latest
    timeout-minutes: 360
    permissions:
      actions: write
      contents: read
    steps:
      - uses: actions/checkout@v4
      - env:
          GH_TOKEN: ${{ github.token }}
        run: python3 .github/pool-watch.py
```

## Files, tools and network

The job runs as user 1001 on a read-only root, so `apt-get` and `sudo` fail. The image is Ubuntu 24.04 with
build-essential, git, curl, jq and python3, without Go, Node or Rust: setup actions install them. `$HOME` (with the
checkout) and `/tmp` are tmpfs, each capped at three quarters of the size's memory and counted against it.
`/build` (`DYNA_CI_BUILD`) is the host slot's persistent folder: its `cargo` is mounted at `CARGO_HOME` and its
`target` at `CARGO_TARGET_DIR`, the paths a box of the repository uses. A slot is emptied when it switches
repositories. A folder over its cap when a job starts (80 GiB, less on a small disk, never under 40 GiB) loses
`target`, then everything. `DYNA_CI_CACHE` is the host's box cache, read-only; it does not contain `/build`.

`/keep` (`DYNA_CI_KEEP`) is writable by concurrent jobs of this repository on this host, including same-repo PRs;
fork PRs are refused. Other hosts start cold. Key entries by input hash. Write temporary files inside `/keep`, then
`mv` them into place (`/tmp` and `$HOME` are tmpfs). This cache is neither in GitHub's cache nor the shared box cache.
A runner start empties it above 20 GiB if idle; low disk space can reclaim it sooner.

The only network is an HTTPS proxy (`https_proxy`) to port 443 of public addresses: plain HTTP, SSH remotes such as
`git@github.com:`, other ports and private or LAN addresses fail, as does a tool that ignores the proxy.

## Speed up Rust builds

On Dyna, rustc runs through `RUSTC_WRAPPER=sccache` into the host's compiler cache, shared with its boxes; a cache
failure falls back to compiling, and an empty `RUSTC_WRAPPER` opts out. Set `CARGO_INCREMENTAL=0` (or the profile
below) for the workspace's own crates to hit it. Keys hold paths and every `CARGO_` variable: setting `CARGO_HOME`,
`CARGO_TARGET_DIR` or another, such as `CARGO_TERM_COLOR`, misses what boxes built. A profile for CI keeps `dev` as
it is: `[profile.ci]` with `inherits = "dev"`, `debug = 0` and `incremental = false`; run `cargo test --profile ci`.
Jobs on GitHub-hosted runners start on a fresh machine: after the toolchain step, add a step with
`if: runner.environment == 'github-hosted'` and `uses: Swatinem/rust-cache@v2`. On Dyna, add no `actions/cache`
for `target`: `/build` and sccache already cover it, and moving it through the proxy makes it slower.

## Add packages to the runner image

A room image named `ci-runner` adds layers for every repository of the room, and a PR cannot change it. Ask your
parent first, since every job of the room gets it. Its folder holds a Containerfile:
```Dockerfile
ARG DYNA_CI_BASE
FROM ${DYNA_CI_BASE}
USER root
RUN apt-get update && apt-get install -y --no-install-recommends mesa-vulkan-drivers && rm -rf /var/lib/apt/lists/*
USER 1001:1001
```
Run `dyna image show ci-runner` and keep the old folder (show gives file names, not contents). Replace it with
`dyna image save ci-runner ./dir` (or the legacy `image` tool on older boxes without `dyna`). Dyna still sets the user, entrypoint, read-only root and network.
A host builds the layer on demand and falls back to the shared image if it fails. Check with a job that uses the new
package; root reads build errors in `dyna host list` (dyna-admin). To undo, save the kept folder again, or run
`dyna image remove ci-runner` if none existed.

## Inspect and control a run

Use `gh` (pass `-R owner/repo`): list runs with `gh run list -R owner/repo`, inspect jobs and steps with
`gh run view RUN -R owner/repo`, and read finished job logs with `gh run view --job JOB -R owner/repo --log`
(GitHub gives no log of a running job, so a missing one does not mean it is stuck; if fallback logs show
`UNKNOWN STEP`, check step names with `gh api repos/owner/repo/actions/runs/RUN/jobs`). Dispatch, rerun and
cancel use `gh workflow run`, `gh run rerun` and `gh run cancel` with GitHub writes `actions`; otherwise ask your
parent. On older boxes without `gh`, use the legacy GitHub MCP tools (`actions_list`, `actions_get`,
`get_job_logs`, `actions_run_trigger`).

## When runs look stuck

Check in order: a queued run with no jobs is not expanded by GitHub yet; a job on `ubuntu-latest` or a "GitHub
Actions" runner never touches Dyna; during an Actions or Webhooks incident on https://www.githubstatus.com, wait
for recovery without rerunning or pushing; a `dyna-*` job of a repository off the "Dyna CI runners" line never
runs. A `dyna-*` job waiting while other pool jobs of the repository run is behind a busy pool: let it wait. One
waiting while none run or just finished points at a dead pool: once the `pool-watch` job (or you) cancelled the
run, rerun it after `DYNA_CI_POOL_UNTIL` has passed, so it routes to GitHub, and tell your parent the run ID, the
job's label and the wait (root: dyna-diagnose).

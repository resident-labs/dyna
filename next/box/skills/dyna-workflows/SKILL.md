---
name: dyna-workflows
description: Use when coordinating many parallel, pipelined or event-driven agents inside your box, or running and steering a workflow script.
---

# Workflows

A workflow script runs **in your own box**. Its agents share your box's files, git and accounts, act as you, and report to you. Pick any profile marked available for workflow agents in `dyna_profiles`. Use workflows for many independent items, a stream of specs, or event handling — use yourself or a child for a single stream. Box concurrency caps are `agent` 2, `small` 6, `medium` 14, `large` 30 (extra calls queue, so use a larger child for wider sweeps).

## Run and inspect

```sh
dyna workflow run review.js --args '{"files":["a.go","b.go"]}'   # prints RUN ID; result arrives as input
dyna workflow status RUN                                         # nodes, inbox items, result
dyna workflow node RUN KEY                                       # prompt and result (KEY prefix from status)
dyna workflow run review.js --continue RUN                       # hot-swap live script or reopen ended run
```

```js
export const meta = {
  name: 'review',               // letters, digits, . _ -
  description: 'Review each file',
  profiles: ['sonnet', 'opus'], // from dyna_profiles; first is the default
  // inbox: true                // persistent run fed via inbox
}
const reviews = await parallel(args.files.map(f => () => agent(`Review ${f} for bugs.`, { label: f, readOnly: true })))
return await agent(`Merge these reviews:\n\n${reviews.join('\n\n')}`, { profile: 'opus' })
```

Plain JavaScript with top-level `await` and `return`. `Date.now()` and `Math.random()` work.

## Script API

- `agent(prompt, opts)` resolves to final text, validated object (`schema`), or `{text | output, branch, commit, files, dir}` (`worktree`). Failures throw an Error with `.label`, `.reason`, `.rawText`. Opts: `label`, `phase`, `lane`, `profile`, `schema`, `name`, `worktree` (`true` or `{base: COMMIT}`), `cwd`, `readOnly` (read/grep/find/ls only), `timeout` (seconds, default 5h), `item`.
- `exec(command, opts)` runs a command (string via `sh -c` or argv array) behind the box build lock and resolves to `{code, stdout, stderr, durationMs}`. Opts: `cwd`, `env`, `timeout`, `check` (default true), `label`, `phase`, `lane`, `item`.
- `parallel(thunks)` runs all at once, turning throws into `{failed: true, label, reason, rawText}`.
- `pipeline(items, ...stages)` streams each item (array or `inbox()`) through stages `(prev, item, index)` with no barrier, turning throws into `{failed: true, …}`. Defaults are `lane` = item key/index and `phase` = stage function name.
- **Multi-item inbox `await` gotcha**: in `pipeline(inbox(), …)` with multiple in-flight inbox items, any call after a stage's first `await` throws `"pass {item}"` unless you pass `{item}` (into `agent`, `exec` or `post`). Only inbox items are tracked in flight, so omit `{item}` in plain array pipelines. `item` also keys the call cache.
- Helpers: `post(text, {data, paths, item})` wakes you, `status(text)` sets the status line, `phase(title)` starts a graph column, `log(text)` writes to the box log, and `args` holds parsed `--args`.

Agents receive the shared prompt and `AGENTS.md`, not your conversation, so pass paths, branches, commits and exact questions. Writable agents can run commands, read-only `gh -R owner/repo`, web search and shared MCP tools (no root-only MCP or GitHub writes). They have `exec`, which runs one shell command (`command`) or a script that does all of that (`code`), unless their profile has `--codemode off` or the box started before this: then `bash`, with `dyna web QUERY` and `dyna mcp`. Both run to their end inside the call, with no jobs, `notify`, `store` or `load`. `readOnly` agents keep file reads and read-only `gh` (no `exec`, `bash` or MCP).

## Worktrees and restart replay

Default agents share your working tree (fine for readers or one writer). Parallel writers collide, so pass `worktree: true` (creates `/box/work/.runs/<run>/<node>` on `<your-branch>-<run-name>-<id>` from `HEAD`, auto-commits leftovers on exit, removes trees when the run ends, leaves branches local until pushed).

On box restart, the script replays from the top. Completed `agent()` calls return cached results (named agents resume their conversations), `post()` sends once, and **`exec()` runs again** — keep `exec()` side effects idempotent or run them inside `agent()`. Changing a prompt creates a new node.

## Persistent runs (`meta.inbox: true`)

One run per name per room owns the inbox and idles when empty. Feed items (`{id, key, text, data, event, from, at}`) with `dyna workflow send NAME "text" [--key K]`, or wire a subscription (root/owner):

```sh
dyna subscription add --room ROOM --on github.pr.changed --where repo=OWNER/REPO \
  --where kind=pushed,opened,ready --inbox pr-review --key '{repo}#{number}' --latest --include-own
```

`--include-own` admits comments, reviews and metadata from the room's GitHub account (PR openings arrive either way). `pipeline(inbox(), ...)` completes an item when its chain finishes (a throw fails the item and notifies you). `for await (const item of inbox())` completes an item on the next iteration (a throw leaves it taken for retry on restart). Named agents (`{name: 'owner/repo#12'}`) keep one conversation across calls within the run, one turn at a time.

## Steering and stopping workers

Copy `RUN` and the full `KEY` from the worker's `[Dyna]` line into `dyna workflow steer`:

```sh
dyna workflow steer RUN "Use the v2 client" --node KEY   # reply to one worker
dyna workflow steer RUN "Skip generated files"           # broadcast to all running agents
dyna workflow stop RUN --node KEY                        # throws "stopped by …" in script (omit --node to stop run)
```

A worker calling `post` with `waitForSteer: true` holds its slot up to 2 minutes. Your final text and `dyna post` do not reach workers, and `dyna workflow send` enqueues a new inbox item instead of replying. Steering an idle named agent queues for its next call without starting one.

## Patterns and cost

Verify finished outputs once against clear criteria with a bounded retry (one fix round) instead of per-step verifier agents. Common shapes: **fan out and reduce** (`parallel` + merge), **pipeline** (barrier-free staged items), **judge panel** (3 independent agents + merge), and **loop until dry** (capped find -> fix sweep).

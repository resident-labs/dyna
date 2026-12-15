---
name: dyna-workflows
description: Use when many agents should work together in code (independent items, a stream of specs, events), or you write or run a workflow script.
---

# Workflows

A workflow is a script that runs **in your own box**. Its agents are in-box agents: they share your box's files, git and accounts,
work as you, and report to you. Use PiG profiles or agy profiles marked available for workflow agents in dyna_profiles. You get the run's result, script posts and agent posts.
Use `dyna workflow` below (on older boxes without `dyna`, the legacy `workflow` tool takes the same actions except `node`).

**When it pays:** many independent items (review 40 files, port 12 modules), a stream of specs to build, or events to handle.
**When it doesn't:** one stream of work: do it yourself, or start a child. Agents share your box: an `agent` box runs 2 at
once, `small` 6, `medium` 14, `large` 30, and more calls queue; for a wider run, start a child with a bigger box to run it.

## Run one

```sh
dyna workflow run review.js --args '{"files":["a.go","b.go"]}'   # prints the run ID; the result comes as an input
dyna workflow status RUN         # nodes, items, result
dyna workflow node RUN KEY       # one node's prompt and result (KEY: the start status shows)
dyna workflow run review.js --continue RUN   # new version: replaces a live script in place, or reopens an ended run
```

```js
export const meta = {
  name: 'review',               // letters, digits, . _ -
  description: 'Review each file',
  profiles: ['sonnet', 'opus'], // from dyna_profiles; the first is the default
  // inbox: true                // a persistent run fed through its inbox (below)
}
const reviews = await parallel(args.files.map(f => () => agent(`Review ${f} for bugs. Answer in one paragraph.`, { label: f, readOnly: true })))
return await agent(`Merge these reviews into one list, most serious first:\n\n${reviews.join('\n\n')}`, { profile: 'opus' })
```

Plain JavaScript with top-level `await` and `return`. `Date.now()` and `Math.random()` work.

## The API

- `agent(prompt, opts)` runs one agent and resolves to its final text. With `schema` (JSON Schema) it resolves to the validated
  object, and with `worktree` to `{text | output, branch, commit, files, dir}`. A failure throws an Error with `.label`, `.reason` and
  `.rawText`. opts: `label`, `phase`, `lane`, `profile`, `schema`, `name`, `worktree` (`true` or `{base: COMMIT}`), `cwd`,
  `readOnly` (read, grep, find, ls only), `timeout` (seconds; 5 h by default), `item`.
- `exec(command, opts)` runs a command with no model (a string through `sh -c`, an array as argv), behind the box's build lock, and
  resolves to `{code, stdout, stderr, durationMs}`. opts: `cwd`, `env`, `timeout`, `check` (default true: non-zero throws), `label`,
  `phase`, `lane`, `item`.
- `parallel(thunks)` runs them all at once and waits for all; a thunk that throws becomes `{failed: true, label, reason, rawText}`.
- `pipeline(items, ...stages)` streams each item through the stages with no barrier: item A can be in stage 3 while B is in stage 1.
  Each stage gets `(prev, item, index)`; a throw drops that item to `{failed: true, …}`. `items` is an array or `inbox()`. In a
  pipeline, a call's `lane` defaults to the item's `key` (or index) and its `phase` to the stage function's name (`async function
  build(spec) {…}`) or "Stage N".
- **Which inbox item a call belongs to.** A stage's calls before its first `await` know their item, and so does every call while
  only one item is in flight. A call after an `await` while several items run throws "pass {item}": give it the stage's item,
  `agent(prompt, {item})`, and `post(text, {item})` likewise. The item goes into the call's cache key, so items do not share results.
- `post(text, {data, paths, item})` posts to you, waking you. `status(text)` sets the run's one-line status; `phase(title)` starts a graph
  column; `log(text)` goes to the box log. `args` is the run's `--args`, parsed.

Agents get the shared prompt, AGENTS.md and their role, not your context. Give paths, branches, commits and the exact question;
ask for large outputs as files. Writable agents with `bash` can use `gh -R owner/repo` (read-only GitHub) and shared (non-root-only) room MCP servers under `/box/mcp`; `readOnly` agents keep file reads and read-only GitHub (no bash or room MCP servers).
Agents can `post` to you but have no other Dyna tools or GitHub writes. Their `dyna` command can only post to you and read.

## Writers: one worktree each

By default every agent works in **your working tree**. That is right for readers and for one writer.
**Parallel writers collide in one tree** (one agent's `git add -A` commits another's half-written file; two edit the same line), so
give each `worktree: true`:

```js
const built = await parallel(modules.map(m => () =>
  agent(`Port ${m} to the new API and run its tests. Commit when they pass.`, { worktree: true, label: m })))
// each: { text, branch, commit, files, dir }. Nothing is pushed: merge the branches yourself, or ask an agent to.
```

The tree is `/box/work/.runs/<run>/<node>` on a new branch `<your-branch>-<run-name>-<id>` from your `HEAD`; when the agent ends,
the box commits what it left. Trees go when the run ends; branches stay local. Work that must survive a box replacement is pushed
by an agent or by you.

## After a restart

If your box restarts, the script runs again from the top. Every `agent()` that finished returns its saved result at once, and one
that was running starts again (a named agent continues its conversation). **`exec()` runs again**, so a command with side
effects (a push, opening a PR, a post through the CLI) repeats: make it safe to repeat (`git push` of the same commit, check
before creating) or do it in an agent whose result is saved. `post()` is sent once. A changed prompt is simply a new node.

## Persistent runs: the inbox

`meta.inbox: true` makes the run persistent: it handles items as they arrive and idles while the inbox is empty. One run per name
per room holds the inbox; items wait while none does.

```js
export const meta = { name: 'builder', profiles: ['sonnet', 'opus'], inbox: true }
await pipeline(inbox(),
  spec => agent(`Implement this spec, commit, and say what you changed:\n\n${spec.text}`, { worktree: true }),
  (built, spec) => agent(`Check commit ${built.commit} on ${built.branch} against this spec; fix what falls short and push the branch.\n\n${spec.text}`,
    { profile: 'opus', worktree: { base: built.commit } }),
  (checked, spec) => post(`${spec.key ?? spec.id}: ready on ${checked.branch} at ${checked.commit}`))
```

```sh
dyna workflow send builder "Add a --json flag to dyna room list" --key room-list-json
```

An item is `{id, key, text, data, event, from, at}`. It ends when its chain ends; a chain that throws fails the item and you get
one input naming the stage and reason. `for await (const item of inbox()) {…}` works too: an item ends when the loop asks for the
next; a loop left by a throw leaves its item taken, so the next start handles it again. `dyna workflow stop RUN` ends the run.

A stage that awaits more than once names its item on every later call:

```js
export const meta = { name: 'pr-review', profiles: ['opus'], inbox: true }
await pipeline(inbox(), async function review(item) {
  const { number } = item.event.body.changes[0].pr       // a subscription item carries the event envelope
  const file = `/tmp/pr-${number}.diff`
  await exec(`git fetch -q origin main pull/${number}/head:refs/pr/${number} && git diff origin/main...refs/pr/${number} > ${file}`)
  const verdict = await agent(`Review ${item.key} for real bugs only; its diff is ${file}.`, { item, name: item.key, readOnly: true })
  await post(`${item.key}: ${verdict}`, { item })
})
```

A subscription feeds it (root or the owner adds it): `dyna subscription add --room ROOM --on github.pr.changed --where repo=OWNER/REPO --where kind=pushed,opened,ready --inbox pr-review --key '{repo}#{number}' --latest --include-own`. `--include-own` also lets in comments, reviews and metadata by the room's GitHub account. PR openings arrive either way.

**Named agents** keep a conversation across calls within the run, one turn at a time: `agent(prompt, {name: 'owner/repo#12'})`
reaches the same reviewer every time that PR comes back.

## Answer a worker

Copy `run` and the full `node` from the `[Dyna]` line into `workflow` with `action: "steer"` and your answer as `text`.
An agent's `post` with `waitForSteer: true` holds its slot for up to two minutes for the next steer; answer promptly.
Your final text and `post` don't go to the agent. `send` adds a new inbox item, not a reply.

```sh
dyna workflow steer RUN "Use the v2 client" --node KEY   # just the agent that posted
dyna workflow steer RUN "Skip generated files"           # every running agent
dyna workflow stop RUN --node KEY                        # its call throws "stopped by …" in the script
```

A label can match several agents. If the node finished, check `status` rather than broadcasting. In a live run a steer to an
idle agent's `name` waits for its next call; it doesn't start one. A script's `post()` and a run result have no worker to answer.

## Checking the result

Check the finished result once, against clear criteria, and send specific failures back with a bounded retry (one fix round per
item), rather than verifying every step. An extra checking agent per step roughly doubles the cost and rarely changes the answer.

## Shapes to compose

- **Fan out and reduce**: `parallel` over items, one agent merges. Pays when items are independent.
- **Pipeline**: per-item chains with no barrier. Pays when stages differ (find, then fix, then check) and items vary in time.
- **Judge panel**: 3 agents answer independently, one picks or merges. Pays when one view could be wrong and it matters.
- **Loop until dry**: repeat find → fix while the finder still finds something, with a cap. Pays on sweeps (lint, flaky tests).

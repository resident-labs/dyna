---
name: dyna-sessions
description: Use when briefing or reviewing child sessions, opening PRs, or troubleshooting turn delivery, git, jobs or build caches.
---

# Brief a child

`dyna session start --goal "Fix the web build" --profile PROFILE --brief-file FILE` starts one. `--goal` is one line that says what the job is, and it shows beside the name Dyna picks and prints. It's only a label. Add `--done-when` when the child should hold the job as a goal, which reports stalls to you and keeps the session from closing after seven idle days. When a child gets a related new job, change its line with `dyna session rename NAME --goal "..."`. Without flags, `rename` picks a name for a session that has an old-style one, and mentions of the old name still work.

A child session suits a stream of work that needs its own context or box, asks questions, or keeps context across wakes. Children building something together share one branch. For many coordinated agents in your own box, use `dyna-workflows`.

For an investigation, give the question. For a lookup, give the exact command. For a search, specify breadth and whether you need locations or a review. Finding excerpts locates code without proving it is right or that a bug is absent.

Taste is design, wording and UI judgment, diagnostics is root-causing failures, and intelligence is reasoning and architecture. Use cheaper profiles for reading or mechanical work and stronger ones for judgment, subject to `AGENTS.md`. A profile's `max concurrent` caps simultaneous workflow agents in one box (none listed means uncapped). `dyna_usage` reports account usage.

# Review and integrate

Open a reviewed branch directly with `dyna pr open --head BRANCH --title "TITLE" --body-file FILE`. Pass `--repo OWNER/REPO` for another room repository and `--base BRANCH` if the target isn't `main`. The room needs `pulls` on that repository. PR events go to the opener.

To combine work from separate branches, start a fresh topic branch per PR from the target and merge the reviewed SHA (`git fetch origin BRANCH` first) or apply an attached patch with `git am`. Reusing a branch updates its existing PR. The approval that counts is on the integrated head.

# Delivery and troubleshooting

`dyna_contacts` lists your parent and siblings and `dyna_children` lists your children. Direct owner inputs reply to the owner. Inputs within a minute of turn end batch into the next turn, except owner, sibling and ancestor posts, your own job completions, question answers and subscription wakes. Context updates propagate to sessions holding the changed section. Compaction also runs on model transfer and when a quiet box above 100,000 tokens is about to stop. Recover exact wording from history, transcripts or source files rather than summaries.

The engine retries a push or fetch once on GitHub 5xx (and `commit_refs` errors on push) when the request body is at most 1 MiB. A second failure names the cause.

Box commands run at low priority (`nice 19`) while host runs do not. A host run survives disconnects and engine restarts and still delivers output and exit code. If a restarted engine cannot reattach, the failure names the restart, host and unit.

`/box/shared` is shared across boxes in the room, and `/box/cache` is shared across rooms and CI on the host. Configured Cargo, Go and pnpm caches share downloads and builds, and Rust uses `sccache`. For a first large Rust build, set `CARGO_INCREMENTAL=0` so workspace crates hit the cache too.

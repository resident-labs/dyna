---
name: dyna-local-proxy
description: Root only. Use when the owner wants Claude Code, Codex or another local harness to use Dyna's accounts.
dyna-audience: root
---

# Point a local harness at Dyna

Dyna can serve its model route to harnesses on the owner's machines so they share the same accounts and routing as boxes.

The proxy key exists only on the owner socket, so these commands never work from a box. Run them where the owner has the `dyna` CLI (on the engine host, or on a desktop with a forwarded owner socket via `--socket PATH`). From a box, use host exec on that machine.

## Setup

1. Print the environment settings:
   ```bash
   dyna proxy env --tool claude   # or --tool codex, or omit --tool for both
   ```
2. Save the output where the owner keeps secrets (a sourced `0600` file, never in a repository or repeated in chat). For Codex, keep the printed `codex()` shell function because Codex ignores `OPENAI_BASE_URL` and exports alone send the key to OpenAI.
3. Keep `dyna proxy serve` running on the harness machine (systemd user unit or tmux). Default port is `7791` — pass the same `--port` to `proxy env` and `proxy serve` if changed.
4. Verify:
   ```bash
   claude -p "say hello" --model claude-opus-5-5
   dyna proxy usage
   ```

## Models and failures

Use real model IDs (like `claude-opus-5-5`), not Dyna profile names. List available models with `curl -H "Authorization: Bearer $OPENAI_API_KEY" "$OPENAI_BASE_URL/models"`.

| Error | Cause and fix |
|---|---|
| `401` | Stale key — re-run `dyna proxy env`. Claude Code retries on `401`, so read its output instead of waiting |
| `unknown provider for model` | No connected account serves that model |
| `No account is connected` | Owner needs to add an account |
| Connection refused | `dyna proxy serve` is not running or uses a different port |

## Limits

One key serves every local tool. `dyna proxy reset` rotates it and invalidates all previously saved files. All local harnesses share one account until it fails over.

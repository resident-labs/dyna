---
name: dyna-extend
description: Use when sessions need a skill or MCP server, an add-on needs editing, disabling or removal, or a Pi package blocks a session.
---

# Manage skills and MCP servers

Use a skill for instructions and scripts (`dyna skill save PATH`, reaches sessions at next box start) or an MCP server for live tools (`dyna mcp add NAME URL_OR_COMMAND`, refreshes live). Check with `dyna skill list` or `dyna mcp list`, and undo with `dyna skill remove NAME` or `dyna mcp remove NAME` in the same scope.

## Scope and delivery

- **Your room** (default): no flag, no approval, wins name clashes with global items. Use this unless the owner asks for global.
- **Every room** (`--global`): waits for approval from the room's root (or the owner when `dyna_room` says so, see `dyna-admin`).
- **Root only** (`--root-only`): visible only to root sessions. Workflow agents cannot see root-only servers. Re-saving the same name preserves `--root-only`.
- **One repository**: `.pi/skills/<name>/SKILL.md` or `.agents/skills/<name>/SKILL.md` loads in boxes on that repo automatically. Dyna commands do not see it, so put a skill there only when the owner asks.

MCP servers refresh live. Find a tool with `dyna mcp search QUERY`, inspect its arguments with `dyna mcp show SERVER TOOL`, then run `dyna mcp invoke --server SERVER --tool TOOL '{}'` with the JSON arguments. Use `dyna mcp read SERVER URI` for a resource or skill. To deliver a skill change immediately, run `dyna session refresh SESSION` and verify `dyna context show skills`.

## Write and save a skill

A skill is a folder with `SKILL.md` and optional relative files:

```markdown
---
name: pdf-tools
description: Use when reading or converting a PDF and plain text tools show nothing.
---

Run `scripts/extract.sh FILE`, then read its output.
```

- `name` is lowercase letters, digits and single hyphens, up to 64 chars. It names the skill (not the folder name) and cannot overwrite a `built-in` skill (`NAME is a built-in skill; pick another name`).
- Every prompt carries `description` (up to 1024 chars), so keep it tight and trigger-first.

Write skills to Dyna's standard:
1. Trigger-first `description` under 200 chars naming the symptom, refusal or intent (not a table of contents).
2. Target ~30–85 lines of non-obvious invariants, defaults, limits and gotchas. Never repeat `--help` flags or teach generic Linux/API basics.
3. Verify every command against `--help` and show one clean example where the shape isn't obvious.
4. For mutable operations, state how to read, change, verify and undo, plus who owns the change. No `IMPORTANT` or `MUST` boosters.

Save with `dyna skill save PATH` where `PATH` is a folder, a single `SKILL.md`, a GitHub repo/folder URL, or a raw `SKILL.md` URL. Saving copies the files, so re-save after edits.

**Host-backed skills**: pass `--host HOST` (repeatable, each a registered host) when the skill drives tools on another machine. Boxes see ` · runs on HOST` and run commands through `bash` with `host` (requires a host grant). Re-saving without `--host` keeps existing hosts, while `--host` replaces them.

## Edit, disable or undo add-ons

Re-saving or re-adding an existing name overwrites it in place with no version history (re-enables disabled items, keeps `--root-only`). Keep a copy of the skill folder, MCP definition or hosts from `list` before modifying.

These owner-CLI commands run on the engine host (`dyna-admin`, `KIND` is `skill`, `package` or `mcp`):

- Set or clear a skill's run-on hosts (omit `--room ROOM` for global): `dyna skill set NAME [--host HOST]... [--room ROOM]` (no `--host` clears)
- Copy a skill folder from a host: `dyna skill save HOST:PATH (--room ROOM | --global)`
- Disable/enable or toggle root-only (omit `--room ROOM` for global): `dyna addon set KIND NAME [--room ROOM] --enabled on|off --root-only on|off`

## Pi package holds

Provider runtimes cannot load Pi package extensions, so enabled packages hold hosted PiG sessions (`pi_packages`, shown as `waiting.name: "Pi packages"` in `dyna session list --json`). ACP sessions and workflow agents ignore Pi packages too. List them with `dyna package list`, disable via owner CLI `dyna addon set package NAME [--room ROOM] --enabled off`, and confirm `Pi packages` clears in `dyna session list --json`.

## MCP servers

```bash
dyna mcp add docs https://example.com/mcp
dyna mcp add files -- npx -y @modelcontextprotocol/server-filesystem /box/work
```

Put `--` before commands with their own flags. Commands run inside each box, so the room image must include them (`dyna-images`). Names are 1–64 chars of `[A-Za-z0-9_-]` with no leading, trailing or double underscore (`dyna` is reserved). Dyna has no MCP secret store and `dyna mcp list` prints URLs and args in plain text, so ask the owner before adding anything requiring a token.

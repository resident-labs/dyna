---
name: dyna-extend
description: Use when sessions need a skill or MCP server, a procedure is worth saving, an add-on needs changing or removing, or a Pi package blocks a session.
---

# Manage skills and MCP servers

Use a skill for instructions and scripts, or an MCP server for tools served by a process or URL.
Skills reach sessions at their next box start. MCP servers refresh live. Enabling a Pi package
blocks provider-hosted PiG sessions that receive it (see “Resolve a Pi package hold”).

| Need | Add | Check |
|---|---|---|
| A procedure or reference, with its scripts | `dyna skill save PATH` | `dyna skill list` |
| Tools from an MCP server | `dyna mcp add NAME URL_OR_COMMAND` | `dyna mcp list` |

Undo a new addition with `dyna skill remove NAME` or `dyna mcp remove NAME` in the same scope.

## Choose where it goes

- **Your room**, the default: no flag, no approval. Add to the room
  unless the owner tells you otherwise. A room item wins a name clash with a global one.
- **Every room**, `--global`: the request waits for a decision by the room's root, or by the
  owner when the root's dyna_room section says so (root: dyna-admin).
- **Root only**, `--root-only` on save or add: only the root session gets it, and other sessions'
  `list` does not show it. Root-only MCP servers stay off `/box/mcp` (so workflow agents cannot see
  them); root inspects and calls them via `dyna mcp show|search|read|invoke`. Saving the same name
  again keeps the mark.
- **One repository**: a skill at `.pi/skills/<name>/SKILL.md` or `.agents/skills/<name>/SKILL.md`
  loads in boxes on that repository by itself. It changes by commit and PR, and Dyna's commands
  do not see it. Put a skill there only when the owner asks.

A session changes only its own room.

## Make it reach sessions now

Check a shared server under `/box/mcp/<name>/` or with `/box/mcp/search`. For a root-only server,
use `dyna mcp show NAME` as root. A failed server produces a notice without stopping the session.
For a skill, run `dyna session refresh SESSION` on each session that needs it now. After restart,
check `dyna context show skills` from that session and read the listed `SKILL.md`.

## Create a skill

A skill is a folder with `SKILL.md` and any files it names by relative path:

```markdown
---
name: pdf-tools
description: Use when you must read or convert a PDF file and plain text tools show nothing.
---

Run `scripts/extract.sh FILE`, then read its output.
```

- `name` is lowercase letters, digits and single hyphens, up to 64 characters; it, not the
  folder's name, names the skill. A built-in skill's name (`built-in` in `dyna skill list`) is
  refused with `NAME is a built-in skill; pick another name`: built-ins cannot be saved over.
- Every prompt carries the description, up to 1024 characters; the body is read only when the
  description matches.

Write it to the standard Dyna's own skills meet:
1. The description says when to open it, in the words of the situation: "Use when …", the
   symptom, the error text or the task. Under 300 characters; not a list of contents.
2. Two or three opening sentences say what the thing is; the headings are the reader's tasks.
3. Every command is exact and copied from a run or from `--help`.
4. For each change: how to read the current value, change it, check it and undo it, and who may.
5. Say only the non-obvious (defaults, limits, costs, silent failures), nothing a tool
   description or the system prompt already says, in under 150 lines. Give outcomes and reasons, and steps in
   order only where the order matters; no emphasis words such as IMPORTANT or MUST, which make agents overdo a rule.

Save it with `dyna skill save ./pdf-tools`. PATH is a folder, a single `SKILL.md` file (saved
alone), or a link: a GitHub link to a repository or folder brings the whole folder, and any other
link must be one `SKILL.md`. Saving copies the files, so save again after each edit; remove it
with `dyna skill remove pdf-tools`.

## A skill whose commands run on a host

When the tool a skill drives lives on another machine, give its run-on hosts:
`dyna skill save ./desk-tools --host HOST`, with `--host` repeated for several. Each must be a
registered host's name, or the save fails with `no host named HOST`. Boxes then see
` · runs on HOST` after the description and run its commands with bash's host set; a session
needs a host grant for that. Nothing is installed on the host. Saving again without `--host`
keeps the hosts; with `--host` it replaces them.

## Change an item after adding it

These are owner methods, refused from a box: the room's root runs them with the owner CLI on the
engine host (dyna-admin); any other session asks its parent. Give `--room ROOM` for a room's
item and leave it out for a global one.

| Change | Command |
|---|---|
| Set a skill's run-on hosts without saving its files | `dyna skill set NAME --host HOST --room ROOM` |
| Clear them | `dyna skill set NAME --room ROOM` |
| Copy a skill folder from a registered host | `dyna skill save HOST:PATH --room ROOM` |
| Turn an item off, or back on | `dyna addon set skill NAME --room ROOM --enabled off` |
| Make an item root only, or not | `dyna addon set mcp NAME --room ROOM --root-only on` |

KIND in `addon set` is `skill`, `package` or `mcp`. Check with the kind's `list`, whose columns are
name, scope, on or off (with "root only"), who added it, and its source.

## Replace an item, and undo it

Saving or adding a name that exists replaces that item in the same scope: its root-only mark
stays, a skill saved without `--host` keeps its hosts, and an item turned off is on again. Dyna
keeps no old version, so record it first:

- **Skill**: keep a copy of the folder you last saved, and note its scope and hosts from
  `dyna skill list`. Undo by saving that copy again in the same scope.
- **MCP server**: note its scope and URL or command from `dyna mcp list`. Add it again with the
  same name and scope and the new URL or command; do not remove it first. Undo by adding the
  noted definition again.
- **Run-on hosts**: note them from `dyna skill list` before `skill set`; undo with `skill set`
  and the old hosts.

After a change or an undo, refresh and check as in "Make it reach sessions now".

## Resolve a Pi package hold

A provider runtime cannot load Pi package extensions from the box. An enabled package can block
first activation and hold a hosted PiG session with `pi_packages`. Refreshing the box won't help.
ACP sessions and workflow agents do not get Pi tools from packages either.

Run `dyna package list` to find enabled room and global packages. A root-only package affects only
root sessions. To disable a room package without losing its definition, run
`dyna addon set package NAME --room ROOM --enabled off` with the owner CLI. Omit `--room ROOM`
for a global package, which affects every room. Check the list again and verify that `Pi packages`
no longer appears under `waiting.name` in `dyna session list --json`. Re-enabling the package
with `--enabled on` restores the hold for affected sessions.

## Add an MCP server

```bash
dyna mcp add docs https://example.com/mcp
dyna mcp add files -- npx -y @modelcontextprotocol/server-filesystem /box/work
```

Put `--` before a command with flags of its own. A command runs inside each box, so the room's
image must have it (dyna-images). Use 1 to 64 letters, digits, underscores or hyphens; no leading,
trailing or double underscore. The name `dyna` is reserved.
Dyna has no place for a server's secret: a token in a URL or argument is stored as plain text that
`mcp list` prints, so ask the owner instead of adding one.

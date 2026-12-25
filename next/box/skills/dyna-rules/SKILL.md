---
name: dyna-rules
description: Root only. Use when the owner asks for a lasting rule, or when editing or trimming AGENTS.md.
dyna-audience: root
---

# Writing AGENTS.md rules

Every session reads the global and room `AGENTS.md` on every request, so every line costs tokens and attention, and a long file is followed less reliably.

## Keep the owner's meaning

Your role text says when a remark becomes a rule. Write down what the owner meant, and no more. Loose words stay loose. If the owner says a message overrides the council when it starts with "OVERRIDE or something along those lines", the rule is:

> A message in which the owner clearly overrules the council, for example by starting it with OVERRIDE, wins. (owner, 2026-12-21)

A list of allowed spaces, colons and quotation marks would turn a casual remark into a trap for the person who made it. Don't widen a rule to similar cases or add penalties either.

## What belongs

Keep a line only if an agent without it would do the wrong thing.
- **Rules**: concrete and checkable, stating when they apply and why ("run `go test ./engine` before a PR", not "test well"). One bullet each, ending with who decided it and when, like `(owner, 2026-11-13)`.
- **Pointers**: a path, host, command or skill everyone should know, in one line.
- **Elsewhere**: procedures belong in a skill or `/box/shared`, current status and work in goals or state files, and tool behavior in tool descriptions. Skip repo overviews and anything the code already shows.
- **Budget**: under ~100 lines per file. Global `AGENTS.md` holds cross-room rules, and room `AGENTS.md` holds room-specific rules.

## Council rules

In a room run by a council, members can agree on rules of their own with `council ask`. These go in the room file's own section, `## Council rules`, apart from the owner's.
- A council rule ends with its last day, 14 days out: `(council, until 2027-01-08)`. After that day it no longer applies, and whoever edits the file next removes it.
- Any member can renew a rule for another 14 days without a vote, by adding one line that says what it prevented.
- The section holds at most ten rules and 750 words. To add one to a full section, drop or shorten another.
- When somebody complains about a council rule, the members say what it prevented, or it goes.
- The council never changes or removes one of the owner's rules. A complaint about one goes to the owner.

## A rule, not a story

- State the current rule directly ("Merge only with approval on the current head and green CI"), not the incident history that created it.
- Edit a rule in place or delete obsolete lines rather than appending a second line that overrides the first.
- Avoid ALL-CAPS emphasis words (`IMPORTANT`, `MUST`, `NEVER`), which push agents to over-apply a rule beyond its reason.
- Pair prohibitions with what to do instead ("Read the token into a variable with … rather than printing it"). Bare don'ts make agents timid.
- Before adding a rule, check both files for overlap and merge duplicates.

## Audit checklist

Read the file as a fresh agent and ask of every line:
1. Is it still true?
2. Would an agent go wrong without it?
3. Is it stated once here and nowhere else (prompt, skill, tool description)?
4. Is it a standing rule rather than a story?

Cut or rewrite any line that fails, and summarize what you removed or rewrote in one line per change in your next report to the owner.

import { test } from "node:test";
import assert from "node:assert/strict";
import type { Event, EventBody, Principal } from "./contract.gen.ts";
import { feedRows, laneParts, ownWords, workParts, workSummary } from "./feed.ts";
import { notice, wake } from "./notices.ts";
import { timelineInput } from "./timeline.ts";

const names: Record<string, string> = { ses_01ROOT: "root", ses_01WORKER: "api-worker" };
const name = (session: string) => names[session] ?? session;
const usage = { model: "m", inputTokens: 0, outputTokens: 0, cacheReadTokens: 0, cacheWriteTokens: 0 };
const event = (body: EventBody, from: Principal = { kind: "engine" }): Event => ({ seq: 1, id: "ev_1", at: "2026-12-09T12:00:00Z", room: "r", from, ...body });
// What the session page shows for the event when a session reads it as an input.
const read = (e: Event) => timelineInput({ id: e.id, seq: e.seq, room: "r", at: e.at, from: e.from, type: e.type, text: JSON.stringify(e.body) }, name);

test("the feed and the session page word an event the same way", () => {
  const worker = { kind: "session", session: "ses_01WORKER" } as const;
  for (const e of [
    event({ type: "session.closed", body: { session: "ses_01WORKER" } }),
    event({ type: "session.profile_changed", body: { session: "ses_01WORKER", profile: "opus" } }),
    event({ type: "session.restarted", body: { session: "ses_01WORKER", refreshed: true } }),
    event({ type: "shell.job.ended", body: { session: "ses_01WORKER", job: "job_1", end: { kind: "exit", code: 2 }, tail: "", description: "Build" } }),
    event({ type: "turn.ended", body: { session: "ses_01WORKER", turn: "t", outcome: "stopped", usage } }, worker),
    event({ type: "op.decided", body: { id: "op_01X", state: "approved", decision: { by: { kind: "session", session: "ses_01ROOT" }, approved: true, at: "" } } }, { kind: "session", session: "ses_01ROOT" }),
  ]) {
    const said = notice(e, { name });
    assert.ok(said);
    assert.equal(read(e).text, said.line);
  }
});

test("the session page names sessions and requests in words, never by ID", () => {
  assert.equal(read(event({ type: "session.closed", body: { session: "ses_01WORKER" } })).text, "api-worker closed");
  const decided = event({ type: "op.decided", body: { id: "op_01X", state: "approved", decision: { by: { kind: "owner" }, approved: true, at: "" } } });
  assert.equal(read(decided).text, "You approved a request");
  assert.equal(read(event({ type: "op.ran", body: { id: "op_01X", state: "done", result: { exitCode: 0 } } })).text, "A request ran");
  assert.deepEqual(read(event({ type: "op.ran", body: { id: "op_01X", state: "failed", result: { exitCode: 1, cause: "host_lost" } } })), { kind: "failed", text: "A request failed: the host stopped answering during the run" });
  for (const text of ["api-worker closed", "You approved a request", "A request ran"]) assert.doesNotMatch(text, /ses_|op_/);
});

test("a line about its own sender carries that session, so its row does not name it twice", () => {
  const ended = event({ type: "turn.ended", body: { session: "ses_01WORKER", turn: "t", outcome: "completed", usage } }, { kind: "session", session: "ses_01WORKER" });
  assert.deepEqual(read(ended), { kind: "line", text: "api-worker finished with no reply", session: "ses_01WORKER" });
});

test("the catalog says which events the feed shows and which stand in their own row", () => {
  const shown = (body: EventBody) => { const said = notice(event(body), { name }); return said && { feed: said.feed, row: !!said.row }; };
  assert.deepEqual(shown({ type: "box.changed", body: { box: "b", session: "ses_01WORKER", from: "ready", to: "stopped" } }), { feed: false, row: false });
  assert.deepEqual(shown({ type: "box.changed", body: { box: "b", session: "ses_01WORKER", from: "ready", to: "lost" } }), { feed: true, row: true });
  assert.deepEqual(shown({ type: "box.changed", body: { box: "b", session: "ses_01WORKER", from: "lost", to: "failed" } }), { feed: false, row: false });
  assert.deepEqual(shown({ type: "session.restarted", body: { session: "ses_01WORKER", stopped: true } }), { feed: true, row: false });
  assert.deepEqual(shown({ type: "session.restarted", body: { session: "ses_01WORKER" } }), { feed: true, row: true });
  assert.deepEqual(shown({ type: "session.profile_changed", body: { session: "ses_01WORKER", profile: "opus" } }), { feed: true, row: false });
  assert.deepEqual(shown({ type: "tool.failed", body: { session: "ses_01WORKER", tool: "bash", error: "exit 1" } }), { feed: true, row: false });
  assert.deepEqual(shown({ type: "shell.job.running", body: { session: "ses_01WORKER", job: "j", ranMinutes: 5, tail: "" } }), { feed: false, row: false });
  assert.deepEqual(shown({ type: "session.account_changed", body: { session: "ses_01WORKER", account: "acc_b", label: "Claude 2", previous: "acc_a", previousLabel: "Claude 1" } }), { feed: true, row: false });
  assert.equal(notice(event({ type: "session.account_changed", body: { session: "ses_01WORKER", account: "acc_b", label: "Claude 2" } }), { name })?.line, "api-worker switched to Claude 2");
  assert.equal(shown({ type: "conversation.read", body: { room: "r", conversation: { kind: "feed" }, seq: 1 } }), undefined);
  // A replaced box's row and its words come from the same notice.
  const moved = event({ type: "session.restarted", body: { session: "ses_01WORKER", previousBox: "old", previousHost: "north" } });
  assert.equal(notice(moved, { name })?.line, "api-worker got a fresh box. The old workspace stayed on north. Jobs and unpushed files did not move.");
  const replaced = event({ type: "session.restarted", body: { session: "ses_01WORKER" } });
  const [row] = feedRows([replaced], { kind: "feed" }).filter(row => row.kind !== "day");
  assert.equal(row.kind === "notice" && notice(row.event, { name })?.line, "api-worker's box was replaced. Unpushed work in the old volume is gone.");
});

test("trouble carries a tone and its raw detail", () => {
  const failedTool = notice(event({ type: "tool.failed", body: { session: "ses_01WORKER", tool: "bash", error: "exit 1" } }), { name });
  assert.deepEqual(failedTool, { session: "ses_01WORKER", kind: "tool", line: "api-worker's bash call failed", feed: true, tone: "warning", detail: "exit 1", count: ["1 tool error", "tool errors"] });
  const job = notice(event({ type: "shell.job.ended", body: { session: "ses_01WORKER", job: "job_1", end: { kind: "exit", code: 1 }, tail: "" } }), { name });
  assert.equal(job?.tone, "warning");
  assert.equal(job?.line, "api-worker's job failed: Exit 1");
});

test("a model failure says what the provider could not do and to switch, never the raw provider error", () => {
  const said = notice(event({ type: "turn.ended", body: { session: "ses_01WORKER", turn: "t", outcome: "failed", cause: "model_failed", error: "503 auth_unavailable", usage } }), { name });
  assert.equal(said?.line, "api-worker's turn failed: The provider could not complete that task. Switch to another model or another provider.");
  assert.equal(said?.line.includes("auth_unavailable"), false);
});

test("a failure notice names model failures with their guidance and keeps other failures as they were", () => {
  const mixed = event({ type: "session.failed", body: { to: "ses_01ROOT", failures: [
    { session: "ses_01HELPER", name: "helper", box: "failed", cause: "start_failed", reason: "host stopped" },
    { session: "ses_01WORKER", name: "api-worker", cause: "model_failed", reason: "503 auth_unavailable" },
  ] } });
  assert.deepEqual(read(mixed), { kind: "failed", text: "helper failed · api-worker failed: The provider could not complete that task. Switch to another model or another provider." });
  assert.equal(read(mixed).text.includes("auth_unavailable"), false);
  const bothModel = event({ type: "session.failed", body: { to: "ses_01ROOT", failures: [
    { session: "ses_01WORKER", name: "api-worker", cause: "model_failed" },
    { session: "ses_01LEAD", name: "api-lead", cause: "model_failed" },
  ] } });
  assert.equal(read(bothModel).text, "api-worker, api-lead failed: The provider could not complete that task. Switch to another model or another provider.");
  const other = event({ type: "session.failed", body: { to: "ses_01ROOT", failures: [
    { session: "ses_01HELPER", name: "helper", box: "failed", cause: "start_failed" },
  ] } });
  assert.equal(read(other).text, "helper failed");
});

const at = (seq: number, seconds: number, body: EventBody, from: Principal = { kind: "engine" }): Event => ({ ...event(body, from), seq, id: `ev_${seq}`, at: new Date(seconds * 1000).toISOString() });
const start = (seq: number, seconds: number, session: string, inputs: string[] = []) => at(seq, seconds, { type: "turn.started", body: { session, turn: `t${seq}`, inputs } });
const end = (seq: number, seconds: number, session: string, turn: string, more: Partial<Extract<EventBody, { type: "turn.ended" }>["body"]> = {}) => at(seq, seconds, { type: "turn.ended", body: { session, turn, outcome: "completed", usage, ...more } });
const text = (parts: { text: string; tone?: string }[]) => parts.map(part => part.tone ? `⚠ ${part.text}` : part.text).join(" · ");

test("a collapsed work row puts trouble first in warning tone, then steering, then who worked, in at most three parts", () => {
  const events = [
    start(1, 0, "ses_01WORKER"),
    at(2, 20, { type: "tool.failed", body: { session: "ses_01WORKER", tool: "bash", error: "exit 1" } }),
    at(3, 30, { type: "tool.failed", body: { session: "ses_01WORKER", tool: "read", error: "no such file" } }),
    at(4, 40, { type: "session.compacted", body: { session: "ses_01WORKER", turn: "t1", tokensBefore: 308_000, tokensAfter: 71_000, usage } }),
    at(5, 50, { type: "shell.job.ended", body: { session: "ses_01WORKER", job: "j1", end: { kind: "exit" }, tail: "" } }),
    end(6, 240, "ses_01WORKER", "t1"),
  ];
  assert.equal(text(workParts(events, name)), "⚠ 2 tool errors · api-worker compacted 308k\u00a0→\u00a071k · api-worker worked for 4 min");
  // Nothing stands out, so it reads as before.
  assert.equal(text(workParts([start(1, 0, "ses_01WORKER"), events[4], end(6, 240, "ses_01WORKER", "t1")], name)), "api-worker worked for 4 min · 1 job");
});

test("jobs left running, box restarts and model changes show; a failed job is trouble", () => {
  const left = [start(1, 0, "ses_01WORKER"), end(2, 60, "ses_01WORKER", "t1", { shellJobs: 2, jobs: ["j1", "j2"] })];
  assert.equal(text(workParts(left, name)), "api-worker worked for 1 min · 2 jobs left running");
  assert.equal(notice(left[1], { name })?.line, "api-worker finished and left 2 jobs running");
  const steered = [start(1, 0, "ses_01WORKER"),
    at(2, 10, { type: "session.profile_changed", body: { session: "ses_01WORKER", profile: "opus" } }, { kind: "owner" }),
    at(3, 20, { type: "session.restarted", body: { session: "ses_01WORKER", refreshed: true } }),
    at(4, 30, { type: "shell.job.ended", body: { session: "ses_01WORKER", job: "j1", end: { kind: "exit", code: 1 }, tail: "" } }),
    end(5, 60, "ses_01WORKER", "t1")];
  assert.equal(text(workParts(steered, name)), "⚠ 1 job failed · api-worker is now on opus · api-worker worked for 1 min");
});

test("a lane's header says what woke the session, how long it worked and how it went", () => {
  const post = at(1, 0, { type: "post.created", body: { text: "go", home: { kind: "feed" } } }, { kind: "session", session: "ses_01ROOT" });
  const own = [start(2, 1, "ses_01WORKER", [post.id]),
    at(3, 30, { type: "tool.failed", body: { session: "ses_01WORKER", tool: "bash", error: "exit 1" } }),
    end(4, 241, "ses_01WORKER", "t2", { outcome: "stopped" })];
  assert.equal(text(laneParts("ses_01WORKER", own, [post], name)), "api-worker woke on root's post · 4 min · ⚠ 1 tool error · ⚠ 1 turn stopped");
  const ci = at(5, 0, { type: "github.pr.changed", body: { session: "ses_01WORKER", changes: [{ pr: { repo: "o/r", number: 7, url: "u", title: "t", author: "a", session: "ses_01WORKER", draft: false, state: "open", head: "h", review: "", ci: "failure", merge: "clean" }, kinds: ["ci_failed"], outside: false }] } });
  assert.equal(wake([ci], { name }), "o/r#7 CI failed");
  assert.equal(wake([post, ci], { name }), "root's post and 1 more");
  // A turn whose wake is outside the window still says it woke.
  assert.equal(text(laneParts("ses_01WORKER", [start(2, 1, "ses_01WORKER", ["gone"]), end(3, 61, "ses_01WORKER", "t2")], [], name)), "api-worker woke · 1 min");
});

test("a job each turn lists again while it runs counts once", () => {
  const events = [start(1, 0, "ses_01ROOT"), end(2, 60, "ses_01ROOT", "t1", { shellJobs: 2, jobs: ["j1", "j2"] }),
    start(3, 70, "ses_01ROOT"), end(4, 120, "ses_01ROOT", "t3", { shellJobs: 2, jobs: ["j1", "j2"] }),
    start(5, 130, "ses_01ROOT"), end(6, 180, "ses_01ROOT", "t5", { shellJobs: 1, jobs: ["j2"] })];
  assert.equal(workSummary(events, name), "root worked for 3 min · 2 jobs left running");
  // An agent too old to name its jobs gives only a count.
  const unnamed = [start(1, 0, "ses_01ROOT"), end(2, 60, "ses_01ROOT", "t1", { shellJobs: 1 }), start(3, 70, "ses_01ROOT"), end(4, 120, "ses_01ROOT", "t3", { shellJobs: 1 })];
  assert.equal(workSummary(unnamed, name), "root worked for 2 min · 2 jobs left running");
});

test("a compaction after its session's turn names that session, on the row and in a lane of its own", () => {
  const compacted = (seq: number, session: string, before: number, after: number) => at(seq, seq * 10, { type: "session.compacted", body: { session, turn: "t", tokensBefore: before, tokensAfter: after, usage } });
  const events = [start(1, 0, "ses_01ROOT"), compacted(2, "ses_01WORKER", 147_000, 56_000), compacted(3, "ses_01REVIEW", 111_000, 54_000), end(4, 240, "ses_01ROOT", "t1")];
  const named = (session: string) => ({ ses_01REVIEW: "reviewer" } as Record<string, string>)[session] ?? name(session);
  assert.equal(workSummary(events, named), "api-worker compacted 147k\u00a0→\u00a056k · reviewer compacted 111k\u00a0→\u00a054k · root worked for 4 min");
  assert.equal(text(laneParts("ses_01WORKER", [events[1]], [], named)), "api-worker · compacted 147k\u00a0→\u00a056k");
  const twice = [events[1], compacted(5, "ses_01WORKER", 200_000, 60_000)];
  assert.equal(workSummary([...twice, events[0], events[3]], named), "2 compactions by api-worker · root worked for 4 min");
  assert.equal(text(laneParts("ses_01WORKER", twice, [], named)), "api-worker · 2 compactions");
});

test("words in a session's own lane drop its name", () => {
  assert.equal(ownWords("boxes-lead compacted 308k → 71k", "boxes-lead"), "compacted 308k → 71k");
  assert.equal(ownWords("boxes-lead's job failed: Exit 1", "boxes-lead"), "job failed: Exit 1");
  assert.equal(ownWords("model changes for boxes-lead", "boxes-lead"), "model changes");
  assert.equal(ownWords("root approved a request", "boxes-lead"), "root approved a request");
});

test("a model change counts in its session's lane", () => {
  const changed = at(2, 10, { type: "session.profile_changed", body: { session: "ses_01WORKER", profile: "opus" } }, { kind: "owner" });
  assert.equal(notice(changed, { name })?.session, "ses_01WORKER");
  assert.equal(text(laneParts("ses_01WORKER", [start(1, 0, "ses_01WORKER"), changed, end(3, 60, "ses_01WORKER", "t1")], [], name)), "api-worker woke · 1 min · now on opus");
});

test("a work row knows what woke its turns, and a compaction after the session's post still joins its turn", () => {
  const post = at(1, 0, { type: "post.created", body: { text: "go", home: { kind: "feed" } } }, { kind: "owner" });
  const reply = at(3, 20, { type: "post.created", body: { text: "on it", home: { kind: "feed" } } }, { kind: "session", session: "ses_01WORKER" });
  const compacted = at(4, 30, { type: "session.compacted", body: { session: "ses_01WORKER", turn: "t2", usage } });
  const rows = feedRows([post, start(2, 10, "ses_01WORKER", [post.id]), reply, compacted, end(5, 35, "ses_01WORKER", "t2")], { kind: "feed" }).filter(row => row.kind !== "day");
  assert.deepEqual(rows.map(row => row.kind), ["post", "post", "work"]);
  const work = rows[2];
  assert.ok(work.kind === "work");
  assert.deepEqual(work.inputs.map(event => event.id), [post.id]);
  assert.equal(text(laneParts("ses_01WORKER", work.events, work.inputs, name)), "api-worker woke on your post · under a minute · compacted its conversation");
});

test("a work row counts what its notices count, in the catalog's order", () => {
  const events = [
    at(1, 0, { type: "turn.started", body: { session: "ses_01WORKER", turn: "t", inputs: [] } }),
    at(2, 30, { type: "shell.job.ended", body: { session: "ses_01WORKER", job: "j1", end: { kind: "exit" }, tail: "" } }),
    at(3, 40, { type: "shell.job.ended", body: { session: "ses_01WORKER", job: "j2", end: { kind: "exit" }, tail: "" } }),
    at(4, 50, { type: "op.decided", body: { id: "op_1", state: "approved", decision: { by: { kind: "session", session: "ses_01ROOT" }, approved: true, at: "" } } }, { kind: "session", session: "ses_01ROOT" }),
    at(5, 120, { type: "turn.ended", body: { session: "ses_01WORKER", turn: "t", outcome: "stopped", usage } }),
  ];
  assert.equal(workSummary(events, name), "1 turn stopped · api-worker worked for 2 min · 2 jobs");
});

test("a prompt update names its sections, and one edit reaching several sessions folds into one part", () => {
  const sections = [{ name: "project_context", change: "changed" as const, added: 3, removed: 1, diff: "@@ -1,2 +1,4 @@\n a\n-b\n+c\n+d\n+e" }, { name: "dyna_profiles", change: "changed" as const, added: 1, removed: 1, diff: "@@ -1 +1 @@\n-x\n+y" }];
  const update = (session: string, seq: number): Event => ({ ...event({ type: "session.prompt_updated", body: { session, sections } }), seq, id: `ev_${seq}` });
  const said = notice(update("ses_01WORKER", 1), { name });
  assert.equal(said?.line, "Prompt update · AGENTS.md +3 −1 · Profiles +1 −1");
  assert.equal(said?.feed, true);
  assert.equal(workSummary([update("ses_01WORKER", 1)], name), "api-worker's AGENTS.md and Profiles updated");
  assert.equal(workSummary([update("ses_01WORKER", 1), update("ses_01ROOT", 2), update("ses_01OTHER", 3)], name), "AGENTS.md and Profiles updated for 3 sessions");
  // Different changes count as prompt updates.
  const other = { ...update("ses_01ROOT", 4), body: { session: "ses_01ROOT", sections: [{ name: "dyna_goal", change: "added" as const, added: 2, removed: 0, diff: "@@ -0,0 +1,2 @@\n+a\n+b" }] } } as Event;
  assert.equal(workSummary([update("ses_01WORKER", 1), other], name), "2 prompt updates");
  assert.equal(notice(other, { name })?.line, "Prompt update · Goal +2");
  // A lane names its session, so its header drops the name.
  assert.deepEqual(laneParts("ses_01WORKER", [update("ses_01WORKER", 1)], [], name).map(part => part.text), ["api-worker", "AGENTS.md and Profiles updated"]);
});

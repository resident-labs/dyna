import { test } from "node:test";
import assert from "node:assert/strict";
import type { Event, EventBody, Principal } from "./contract.gen.ts";
import { feedRows, workSummary } from "./feed.ts";
import { notice } from "./notices.ts";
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
  assert.deepEqual(shown({ type: "session.restarted", body: { session: "ses_01WORKER", stopped: true } }), { feed: false, row: false });
  assert.deepEqual(shown({ type: "session.restarted", body: { session: "ses_01WORKER" } }), { feed: true, row: true });
  assert.deepEqual(shown({ type: "session.profile_changed", body: { session: "ses_01WORKER", profile: "opus" } }), { feed: false, row: false });
  assert.deepEqual(shown({ type: "tool.failed", body: { session: "ses_01WORKER", tool: "bash", error: "exit 1" } }), { feed: false, row: false });
  assert.equal(shown({ type: "conversation.read", body: { room: "r", conversation: { kind: "feed" }, seq: 1 } }), undefined);
  // A replaced box's row and its words come from the same notice.
  const replaced = event({ type: "session.restarted", body: { session: "ses_01WORKER" } });
  const [row] = feedRows([replaced], { kind: "feed" }).filter(row => row.kind !== "day");
  assert.equal(row.kind === "notice" && notice(row.event, { name })?.line, "api-worker's box was replaced. Unpushed work in the old volume is gone.");
});

test("trouble carries a tone and its raw detail", () => {
  const failedTool = notice(event({ type: "tool.failed", body: { session: "ses_01WORKER", tool: "bash", error: "exit 1" } }), { name });
  assert.deepEqual(failedTool, { session: "ses_01WORKER", kind: "tool", line: "api-worker's bash call failed", feed: false, tone: "warning", detail: "exit 1" });
  const job = notice(event({ type: "shell.job.ended", body: { session: "ses_01WORKER", job: "job_1", end: { kind: "exit", code: 1 }, tail: "" } }), { name });
  assert.equal(job?.tone, "warning");
  assert.equal(job?.line, "api-worker's job failed: Exit 1");
});

test("a work row counts what its notices count, in the catalog's order", () => {
  const at = (seq: number, seconds: number, body: EventBody, from: Principal = { kind: "engine" }): Event => ({ ...event(body, from), seq, id: `ev_${seq}`, at: new Date(seconds * 1000).toISOString() });
  const events = [
    at(1, 0, { type: "turn.started", body: { session: "ses_01WORKER", turn: "t", inputs: [] } }),
    at(2, 30, { type: "shell.job.ended", body: { session: "ses_01WORKER", job: "j1", end: { kind: "exit" }, tail: "" } }),
    at(3, 40, { type: "shell.job.ended", body: { session: "ses_01WORKER", job: "j2", end: { kind: "exit" }, tail: "" } }),
    at(4, 50, { type: "op.decided", body: { id: "op_1", state: "approved", decision: { by: { kind: "session", session: "ses_01ROOT" }, approved: true, at: "" } } }, { kind: "session", session: "ses_01ROOT" }),
    at(5, 120, { type: "turn.ended", body: { session: "ses_01WORKER", turn: "t", outcome: "stopped", usage } }),
  ];
  assert.equal(workSummary(events, name), "api-worker worked for 2 min · 1 turn stopped · 2 jobs · 1 approval by root");
});

import { test } from "node:test";
import assert from "node:assert/strict";
import type { Workflow2Node, Workflow2Run } from "./contract.gen.ts";
import { applyItem, applyNode, execResult, exitCode, graphPath, graphRoute, nodeSub, progress, resultOf, shortSpan, stripRuns } from "./workflow2.ts";

const usage = { model: "", inputTokens: 0, outputTokens: 0, cacheReadTokens: 0, cacheWriteTokens: 0 };
const run = (id: string, fields: Partial<Workflow2Run> = {}): Workflow2Run => ({ run: id, room: "r", session: "s", name: id, profiles: ["p"], version: 1, state: "running",
  queued: 0, running: 0, done: 0, failed: 0, usage, started: "2026-12-10T10:00:00Z", ...fields });
const node = (key: string, fields: Partial<Workflow2Node> = {}): Workflow2Node => ({ run: "wf", key, seq: 1, kind: "agent", label: key, state: "running", toolCalls: 0, usage, started: "2026-12-10T10:00:00Z", ...fields });
const now = Date.parse("2026-12-10T12:00:00Z");

test("a session's strip lists its runs, live first and newest first, and runs older than a day go behind more", () => {
  const runs = [run("old", { state: "done", ended: "2026-12-08T10:00:00Z" }), run("ended", { state: "failed", ended: "2026-12-10T11:00:00Z" }),
    run("a", { started: "2026-12-10T09:00:00Z" }), run("idle", { state: "idle", started: "2026-12-10T11:30:00Z" }), run("other", { session: "x" })];
  const { recent, older } = stripRuns(runs, { session: "s" }, now);
  assert.deepEqual(recent.map(item => item.run), ["idle", "a", "ended"]);
  assert.deepEqual(older.map(item => item.run), ["old"]);
});

test("the feed's strip lists every live run in the room and root's ended ones", () => {
  const runs = [run("child-live", { session: "child" }), run("child-ended", { session: "child", state: "done", ended: "2026-12-10T11:00:00Z" }),
    run("root-ended", { session: "root", state: "done", ended: "2026-12-10T11:00:00Z" })];
  const { recent } = stripRuns(runs, { root: session => session === "root" }, now);
  assert.deepEqual(recent.map(item => item.run), ["child-live", "root-ended"]);
});

test("a chip's progress says how far a run is", () => {
  assert.equal(progress(run("a", { done: 10, failed: 2, running: 4, queued: 24 })), "12/40");
  assert.equal(progress(run("a")), "");
  assert.equal(progress(run("a", { inbox: true, state: "idle", waiting: 3 })), "3 waiting");
  assert.equal(progress(run("a", { inbox: true, state: "idle" })), "");
  assert.equal(progress(run("a", { state: "done", done: 150 })), "150 nodes");
  assert.equal(progress(run("a", { state: "failed", done: 3, failed: 1 })), "1 failed");
});

test("spans read short", () => {
  assert.equal(shortSpan(900), "<1s");
  assert.deepEqual([shortSpan(42_000), shortSpan(28 * 60_000), shortSpan(125 * 60_000), shortSpan(120 * 60_000)], ["42s", "28m", "2h 5m", "2h"]);
});

test("a graph path round-trips through its route", () => {
  const match = graphRoute.exec(graphPath("room 1", "wf_abc"));
  assert.deepEqual([decodeURIComponent(match![1]), match![2]], ["room 1", "wf_abc"]);
});

test("a late running row never undoes an end, and a restarted node replaces it", () => {
  const done = [node("a", { state: "done", toolCalls: 9 })];
  assert.equal(applyNode(done, node("a", { toolCalls: 3 })), done);
  const again = applyNode(done, node("a", { started: "2026-12-10T11:00:00Z" }));
  assert.equal(again[0].state, "running");
  assert.equal(applyNode([node("a", { toolCalls: 5 })], node("a", { toolCalls: 2 }))[0].toolCalls, 5);
  assert.deepEqual(applyNode(done, node("b")).map(item => item.key), ["a", "b"]);
});

test("a new item leads the newest-first list and a changed one keeps its place", () => {
  const item = (id: string, state: "waiting" | "done" = "waiting") => ({ id, name: "n", from: { kind: "owner" as const }, state, created: "2026-12-10T10:00:00Z" });
  const items = applyItem([item("b"), item("a")], item("c"));
  assert.deepEqual(items.map(i => i.id), ["c", "b", "a"]);
  assert.equal(applyItem(items, item("b", "done"))[1].state, "done");
});

test("results read as text or data, and exec results give their code", () => {
  assert.deepEqual(resultOf('"## Done"'), { text: "## Done" });
  assert.deepEqual(resultOf('{"fixed":4}'), { json: '{"fixed":4}', value: { fixed: 4 } });
  assert.equal(resultOf("null"), undefined);
  assert.deepEqual(execResult('{"code":1,"stdout":"","stderr":"boom","durationMs":30}'), { code: 1, stdout: "", stderr: "boom", durationMs: 30 });
  assert.equal(exitCode("exit code 2: tests failed"), 2);
  assert.equal(nodeSub({ label: "Check it", phase: "Review", lane: "pr-12", profile: "sonnet" }), "Review · pr-12 · sonnet");
  assert.equal(nodeSub({ label: "Review pr-12", phase: "Review", lane: "pr-12", profile: "sonnet" }), "Review · sonnet");
});

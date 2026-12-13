import { test } from "node:test";
import assert from "node:assert/strict";
import type { Event, TranscriptItem, Workflow2Node, Workflow2Run } from "../contract.gen.ts";
import { decodeEvent } from "../event.ts";
import { feedRows } from "../feed.ts";
import { steerInput } from "../timeline.ts";
import { notice } from "../notices.ts";
import { agentConversation, applyItem, applyNode, execResult, exitCode, graphPath, graphRoute, nodeSub, progress, resultOf, shortSpan, stripRuns, tokens, workflowLink } from "./workflow.ts";

const usage = { model: "", inputTokens: 0, outputTokens: 0, cacheReadTokens: 0, cacheWriteTokens: 0 };
const run = (id: string, fields: Partial<Workflow2Run> = {}): Workflow2Run => ({ run: id, room: "r", session: "s", name: id, profiles: ["p"], version: 1, state: "running",
  queued: 0, running: 0, done: 0, failed: 0, usage, started: "2026-12-10T10:00:00Z", ...fields });
const node = (key: string, fields: Partial<Workflow2Node> = {}): Workflow2Node => ({ run: "wf", key, seq: 1, kind: "agent", label: key, state: "running", toolCalls: 0, usage, started: "2026-12-10T10:00:00Z", ...fields });

test("a DM leads with its running work, then listeners; all finished states move to history by end time", () => {
  const runs = [run("old", { state: "done", ended: "2026-12-08T10:00:00Z" }), run("ended", { state: "failed", ended: "2026-12-10T11:00:00Z" }),
    run("a", { started: "2026-12-10T09:00:00Z" }), run("idle", { state: "idle", started: "2026-12-10T11:30:00Z" }), run("other", { session: "x" }),
    run("b"), run("stop", { state: "stopped", ended: "2026-12-10T10:01:00Z" }), run("elsewhere", { state: "done", session: "x" })];
  const { active, finished } = stripRuns(runs, "s");
  assert.deepEqual(active.map(item => item.run), ["b", "a", "idle"]);
  assert.deepEqual(finished.map(item => item.run), ["ended", "stop", "old"]);
});

test("the feed includes both root and child workflows in activity and history", () => {
  const runs = [run("child-live", { session: "child" }), run("child-ended", { session: "child", state: "done", ended: "2026-12-10T11:00:00Z" }),
    run("root-live", { session: "root" }), run("root-ended", { session: "root", state: "done", ended: "2026-12-10T10:00:00Z" })];
  const { active, finished } = stripRuns(runs);
  assert.deepEqual(active.map(item => item.run), ["child-live", "root-live"]);
  assert.deepEqual(finished.map(item => item.run), ["child-ended", "root-ended"]);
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

test("a steer links to the exact worker, a script to its run, and legacy and cross-room posts to neither", () => {
  const via = { run: "wf_review", name: "review", label: "Check (mobile)", node: "same-prefix/2+3&4" };
  const steer = steerInput({ id: "s", turn: "t", kind: "steer", at: "", via });
  assert.deepEqual(workflowLink("room 1", steer), { href: "/r/room%201/w/wf_review?node=same-prefix%2F2%2B3%264", name: "review", label: "review › Check (mobile)" });
  assert.equal(workflowLink("r", { via: { run: via.run, name: via.name } })?.href, "/r/r/w/wf_review");
  assert.equal(workflowLink("r", { via: { run: "", name: "" } }), undefined);
  assert.equal(workflowLink("r", { via, source: { room: "other", roomName: "Other", sessionName: "root" } }), undefined);
});

test("consecutive posts from workers with the same label group by node", () => {
  const home = { kind: "dm", session: "s" } as const;
  const posts = ["a", "a", "b"].map((node, i): Event => ({ id: String(i), seq: i + 1, at: "2026-12-10T10:00:00Z", from: { kind: "session", session: "s" },
    type: "post.created", body: { home, text: "hello", via: { run: "wf", name: "review", label: "Check", node } } }));
  assert.deepEqual(feedRows(posts, home).filter(row => row.kind === "post").map(row => row.first), [true, false, true]);
});

test("progress stays local to a node; only state changes need to reconsider focus", () => {
  const nodes = new Map<string, Workflow2Node>();
  assert.equal(applyNode(nodes, node("a")), "layout");
  for (const toolCalls of [2, 5, 3]) assert.equal(applyNode(nodes, node("a", { toolCalls })), undefined);
  assert.equal(nodes.get("a")?.toolCalls, 5);
  const done = node("a", { state: "done", toolCalls: 9 });
  assert.equal(applyNode(nodes, done), "focus");
  assert.equal(applyNode(nodes, node("a", { toolCalls: 3 })), undefined);
  assert.equal(nodes.get("a"), done, "a late running row never undoes an end");
  const again = node("a", { started: "2026-12-10T11:00:00Z" });
  assert.equal(applyNode(nodes, again), "focus");
  assert.equal(nodes.get("a"), again, "a new attempt resets the tool count");
});

test("a delayed row from a previous attempt cannot replace a newer start or put it back in its queue", () => {
  const running = node("a", { agent: "worker", started: "2026-12-10T11:00:00Z" });
  const nodes = new Map([["a", running]]);
  applyNode(nodes, node("a", { state: "failed", toolCalls: 8 }));
  assert.equal(nodes.get("a"), running);
  const queued = node("a", { state: "queued", started: undefined, agent: "worker" });
  applyNode(nodes, queued);
  assert.equal(nodes.get("a"), running);
  const next = { ...queued, agent: "next" };
  applyNode(nodes, next);
  assert.equal(nodes.get("a"), next, "a new queued attempt has its own agent");
});

test("even a known key needs a new layout when its placement changes", () => {
  for (const change of [{ phase: "Build" }, { lane: "web" }, { item: "pr" }, { seq: 2 }]) {
    const nodes = new Map([["a", node("a", { state: "failed" })]]);
    const again = node("a", { started: "2026-12-10T11:00:00Z", ...change });
    assert.equal(applyNode(nodes, again), "layout");
    assert.equal(nodes.get("a"), again);
  }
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

test("a token figure reads short, and no usage reads as nothing", () => {
  assert.deepEqual([tokens(usage), tokens({ ...usage, inputTokens: 999 }), tokens({ ...usage, inputTokens: 1000, outputTokens: 500 }), tokens({ ...usage, cacheReadTokens: 2_500_000 })], ["", "999", "1.5k", "2.5M"]);
});

test("the first workflows' stored events still decode: a run's end is a plain row, and a step or status line is none", () => {
  const ended = { seq: 3, id: "e", at: "2026-01-01T00:00:03Z", from: { kind: "engine" }, type: "workflow.ended", body: { run: "wf", session: "crew", name: "sweep", state: "failed", steps: 12, failed: 2, usage } };
  const decoded = decodeEvent(ended) as Event;
  assert.ok(decoded);
  assert.ok(decodeEvent({ ...ended, body: { ...ended.body, steps: undefined } }), "an event from before steps were counted still decodes");
  const rows = (events: Event[]) => feedRows(events, { kind: "feed" }).filter(row => row.kind !== "day");
  assert.deepEqual(rows([decoded]).map(row => row.kind === "notice" && notice(row.event, { name: () => "" })?.line), ["Workflow sweep failed"]);
  const step = { toolCalls: 0, key: "a", kind: "agent", name: "a", state: "done", usage, started: "2026-01-01T00:00:00Z" };
  const change = decodeEvent({ seq: 0, id: "s", at: "2026-01-01T00:00:00Z", from: { kind: "engine" }, type: "workflow.step_changed", body: { run: "wf", session: "crew", step, steps: 1, running: 0, failed: 0 } });
  const line = decodeEvent({ seq: 0, id: "l", at: "2026-01-01T00:00:00Z", from: { kind: "engine" }, type: "workflow.status_changed", body: { run: "wf", session: "crew", status: "Wave 3" } });
  assert.ok(change && line);
  assert.deepEqual(rows([{ ...change, seq: 1 }, { ...line, seq: 2 }]), []);
});

test("today's run, node and item rows decode with seq 0 and add no row to a conversation", () => {
  const changed = decodeEvent({ seq: 0, id: "c", at: "2026-12-10T10:00:00Z", from: { kind: "engine" }, type: "workflow.changed", body: { run: run("wr") } });
  const moved = decodeEvent({ seq: 0, id: "n", at: "2026-12-10T10:00:00Z", from: { kind: "engine" }, type: "workflow.node", body: { node: node("a") } });
  assert.ok(changed && moved);
  assert.equal(decodeEvent({ seq: 0, id: "e", at: "", from: { kind: "engine" }, type: "workflow.ended", body: { run: "wf", session: "crew", name: "sweep", state: "done", failed: 0, usage } }), undefined, "a stored end has a seq");
  assert.deepEqual(feedRows([{ ...changed, seq: 1 }, { ...moved, seq: 2 }], { kind: "feed" }).filter(row => row.kind !== "day"), []);
});

test("an agent thread uses its real first input and keeps posts readable without repeating the final", () => {
  const prompt: TranscriptItem = { id: "ask", kind: "steer", text: "Check it. Your parent adds: read notes", turn: "a", at: "" };
  const steer: TranscriptItem = { ...prompt, id: "later", index: 5, text: "More context" };
  const call: TranscriptItem = { ...prompt, kind: "tool", id: "call", index: 1, tool: "post", arguments: '{"text":"Good so far"}', ended: "done" };
  const text: TranscriptItem = { ...prompt, id: "reply", index: 6, kind: "text", text: "Looks good" };
  const turn = agentConversation([prompt, call, steer, text], "Looks good\n");
  assert.equal(turn.prompt, prompt);
  assert.equal(turn.messages[0].posts?.[0].text, "Good so far");
  assert.equal(turn.messages[1], steer);
  assert.equal(turn.fallback, undefined);
  assert.equal(agentConversation([steer]).prompt, undefined, "a page may start at a later steer");
  assert.equal(agentConversation([{ ...call, failed: true }]).messages[0].posts, undefined);
  assert.equal(agentConversation([text], "Different").fallback, "Different");
  const clipped = agentConversation([{ ...text, more: true }], "Looks good to me");
  assert.equal(clipped.messages[0].text, "Looks good to me");
  assert.equal(clipped.fallback, undefined);
});


test("a final joined across a steer is only a fallback if some answer is missing or out of order", () => {
  const first: TranscriptItem = { id: "1", kind: "text", text: "First reply", turn: "a", at: "" };
  const steer: TranscriptItem = { ...first, id: "2", kind: "steer", text: "Second question" };
  const second: TranscriptItem = { ...first, id: "3", text: "Second reply" };
  const reply = "First reply\n\nSecond reply";
  assert.equal(agentConversation([first, steer, second], reply).fallback, undefined);
  assert.equal(agentConversation([first, steer, { ...first, text: "Working on it" }, second], reply).fallback, undefined);
  assert.equal(agentConversation([first, steer], reply).fallback, reply);
  assert.equal(agentConversation([steer, second], reply).fallback, reply);
  assert.equal(agentConversation([second, steer, first], reply).fallback, reply);
});

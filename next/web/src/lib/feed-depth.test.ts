import test from "node:test";
import assert from "node:assert/strict";
import { feedRows } from "./feed.ts";
import { loadCommentary, loadFeedDepth, saveCommentary, saveFeedDepth, sessionDepths, showsPost, type FeedDepth } from "./feed-depth.ts";
import type { Event, Principal } from "./contract.gen.ts";

const session = (session: string): Principal => ({ kind: "session", session });
const owner: Principal = { kind: "owner" };
const depths = sessionDepths([
  { session: "deep", parent: "worker" }, { session: "root" },
  { session: "lead", parent: "root" }, { session: "lead-b", parent: "root" },
  { session: "worker", parent: "lead" }, { session: "deeper", parent: "deep" },
  { session: "orphan", parent: "closed" },
]);
const post = (seq: number, from: Principal, mentions: Principal[]): Event => ({
  id: `event-${seq}`, seq, at: "2026-11-06T10:00:00Z", room: "room-a", from,
  type: "post.created", body: { home: { kind: "feed" }, text: `post-${seq}`, mentions },
});
test("commentary adds both sides of a DM to every audience, once, and never moves the New line", () => {
  const home = { kind: "dm" as const, session: "deep" };
  const dm = (seq: number, from: Principal): Event => ({ id: `dm-${seq}`, seq, at: "2026-11-06T10:00:00Z", room: "room-a", from, type: "post.created", body: { home, text: `dm-${seq}` } });
  const ended = (seq: number, feedToo: boolean): Event => ({ id: `end-${seq}`, seq, at: "2026-11-06T10:00:00Z", room: "room-a", from: { kind: "engine" }, type: "turn.ended", body: {
    session: "deep", turn: `turn-${seq}`, outcome: "completed", final: `final-${seq}`, usage: { model: "m", inputTokens: 0, outputTokens: 0, cacheReadTokens: 0, cacheWriteTokens: 0 },
    replies: [{ reply: { kind: "final", home, target: owner } }, ...feedToo ? [{ reply: { kind: "final" as const, home: { kind: "feed" as const }, target: owner } }] : []],
  } });
  const events = [dm(1, owner), dm(2, session("deep")), ended(3, false), ended(4, true)];
  const rows = (mode: FeedDepth, commentary: boolean) => feedRows(events, { kind: "feed" }, [], 1, new Set(), { mode, depths, commentary });
  for (const mode of ["root", "leads", "all"] as const) {
    assert.deepEqual(rows(mode, false).flatMap(row => row.kind === "post" ? [row.text] : []), ["final-4"]);
    assert.deepEqual(rows(mode, true).flatMap(row => row.kind === "post" ? [[row.text, row.aside?.dm]] : []), [["dm-1", "deep"], ["dm-2", "deep"], ["final-3", "deep"], ["final-4", undefined]]);
  }
  const shown = rows("all", true);
  const next = shown[shown.findIndex(row => row.kind === "new") + 1];
  assert.equal(next.kind === "post" && next.text, "final-4");
});

test("an agent's post that names @user is addressed to the owner, so every audience shows it", () => {
  const said = (seq: number, text: string, mentions?: Principal[], more = {}): Event => ({ ...post(seq, session("deep"), []), body: { home: { kind: "feed" }, text, mentions, ...more } } as Event);
  const events = [
    said(1, "@user it's fixed"), said(2, "@user @worker it's fixed", [session("worker")]), said(3, "write `@user` for her", [session("worker")]),
    said(4, "@user from elsewhere", [session("worker")], { source: { room: "room-b", roomName: "b" } }), { ...said(5, "@user me"), from: owner },
    said(6, "> @user quote\n\nOn it", [session("worker")]),
  ];
  const to = (mode: FeedDepth) => feedRows(events, { kind: "feed" }, [], 0, new Set(), { mode, depths }).flatMap(row => row.kind === "post" ? [[row.text.slice(0, 12), row.to]] : []);
  assert.deepEqual(to("all").map(([, to]) => to), [[owner], [owner, session("worker")], [session("worker")], [session("worker")], [], [session("worker")]]);
  assert.deepEqual(to("root").map(([text]) => text), ["@user it's f", "@user @worke", "@user me"]);
});

test("a final answer to a DM and to a lead shows in the DM's words wherever the lead's copy does not", () => {
  const ended = (posted?: string): Event => ({ id: "end", seq: 5, at: "2026-11-06T10:00:00Z", room: "room-a", from: { kind: "engine" }, type: "turn.ended", body: {
    session: "worker", turn: "t", outcome: "completed", final: "answer", usage: { model: "m", inputTokens: 0, outputTokens: 0, cacheReadTokens: 0, cacheWriteTokens: 0 },
    replies: [{ reply: { kind: "final", home: { kind: "feed" }, target: session("lead") }, posted }, { reply: { kind: "final", home: { kind: "dm", session: "worker" }, target: owner } }],
  } });
  const shown = (events: Event[], mode: FeedDepth) => feedRows(events, { kind: "feed" }, [], 0, new Set(), { mode, depths, commentary: true })
    .flatMap(row => row.kind === "post" ? [[row.text, row.aside?.dm]] : []);
  assert.deepEqual(shown([ended()], "all"), [["answer", undefined]]);
  for (const mode of ["root", "leads"] as const) assert.deepEqual(shown([ended()], mode), [["answer", "worker"]]);
  const carried = [post(4, session("worker"), [session("lead")]), ended("event-4")];
  assert.deepEqual(shown(carried, "all"), [["post-4", undefined], ["answer", "worker"]]);
  for (const mode of ["root", "leads"] as const) assert.deepEqual(shown(carried, mode), [["answer", "worker"]]);
});

test("an answer with no recipient shows as commentary only when its turn completed", () => {
  const ended = (outcome: "completed" | "failed" | "stopped", dm: boolean): Event => ({ id: "end", seq: 5, at: "2026-11-06T10:00:00Z", room: "room-a", from: { kind: "engine" }, type: "turn.ended", body: {
    session: "root", turn: "t", outcome, final: "answer", usage: { model: "m", inputTokens: 0, outputTokens: 0, cacheReadTokens: 0, cacheWriteTokens: 0 },
    replies: dm ? [{ reply: { kind: "final", home: { kind: "dm", session: "root" }, target: owner } }] : [],
  } });
  const count = (event: Event) => feedRows([event], { kind: "feed" }, [], 0, new Set(), { mode: "root", depths, commentary: true }).filter(row => row.kind === "post").length;
  assert.deepEqual((["completed", "failed", "stopped"] as const).map(outcome => [count(ended(outcome, false)), count(ended(outcome, true))]), [[1, 1], [0, 1], [0, 1]]);
});

test("a work comment stands after the event it followed and obeys the audience", () => {
  const events = [post(1, owner, [session("root")]), post(5, session("root"), [owner])];
  const comments = [{ id: "b", session: "deep", at: "2026-11-06T10:00:00Z", seq: 5, text: "deep" }, { id: "a", session: "root", at: "2026-11-06T10:00:00Z", seq: 1, text: "council" }];
  const texts = (mode: FeedDepth) => feedRows(events, { kind: "feed" }, [], 0, new Set(), { mode, depths, commentary: true }, comments).flatMap(row => row.kind === "post" ? [row.text] : []);
  assert.deepEqual(texts("all"), ["post-1", "council", "post-5", "deep"]);
  assert.deepEqual(texts("root"), ["post-1", "council", "post-5"]);
});

test("the commentary choice stays per room and starts off", () => {
  const kept = new Map<string, string>();
  const storage = () => ({ getItem: (key: string) => kept.get(key) ?? null, setItem: (key: string, value: string) => { kept.set(key, value); } });
  assert.equal(loadCommentary("a", storage), false);
  saveCommentary("a", true, storage);
  assert.equal(loadCommentary("a", storage), true); assert.equal(loadCommentary("b", storage), false);
  saveCommentary("a", false, storage);
  assert.equal(loadCommentary("a", storage), false);
});

const posts = (events: Event[], mode: FeedDepth) => feedRows(events, { kind: "feed" }, [], 0, new Set(), { mode, depths }).filter(row => row.kind === "post");

test("Root hides lead-to-lead despite their shallow depth; Leads includes it", () => {
  const events = [post(1, session("lead"), [session("lead-b")])];
  assert.equal(posts(events, "root").length, 0);
  assert.equal(posts(events, "leads").length, 1);
});

test("depth follows the complete known tree, independent of session list order", () => {
  assert.deepEqual([...depths].sort(), [["deep", 3], ["deeper", 4], ["lead", 1], ["lead-b", 1], ["root", 0], ["worker", 2]]);
  assert.equal(depths.has("orphan"), false, "a missing parent is not a root");
  assert.deepEqual([...sessionDepths([{ session: "root" }, { session: "worker", parent: "root" }])], [["root", 0], ["worker", 1]], "a moved session uses its current parent");
});

test("Root and owner are exact from/to predicates at arbitrary depth in both filtered modes", () => {
  for (const mode of ["root", "leads"] as const) {
    for (const participant of [owner, session("root")]) {
      assert.equal(posts([post(1, participant, [])], mode).length, 1);
      assert.equal(posts([post(1, participant, [session("deeper")])], mode).length, 1);
      assert.equal(posts([post(1, session("deeper"), [participant])], mode).length, 1);
      assert.equal(posts([post(1, session("deep"), [session("lead"), participant, session("deeper")])], mode).length, 1, "every recipient is checked");
    }
  }
});

test("Leads adds known MAX(sender, ALL recipients) depth at most 1, and All never filters", () => {
  const cases: [string, string[], boolean][] = [
    ["lead", [], true], ["lead", ["lead-b"], true], ["worker", ["lead"], false],
    ["lead", ["worker"], false], ["worker", ["worker", "lead-b"], false],
    ["lead", ["lead-b", "worker"], false],
    ["deep", ["lead"], false], ["lead", ["deep"], false], ["deeper", [], false],
    ["lead", ["lead-b", "deep", "worker"], false], ["deep", ["deeper", "lead"], false],
  ];
  for (const [sender, recipients, allowed] of cases) {
    const events = [post(1, session(sender), recipients.map(session))];
    assert.equal(posts(events, "root").length, 0);
    assert.equal(posts(events, "leads").length, Number(allowed), JSON.stringify({ sender, recipients }));
    assert.equal(posts(events, "all").length, 1);
  }
});

test("unknown ancestry fails open in Leads, even with a known deep participant, but not Root", () => {
  for (const unknown of [session("closed"), session("foreign-root"), session("orphan"), { kind: "engine" } as Principal]) {
    for (const [from, to] of [[unknown, []], [unknown, [session("deep")]], [session("deep"), [unknown]], [session("lead"), [unknown, session("deep")]], [session("lead"), [session("deep"), unknown]]] as [Principal, Principal[]][]) {
      assert.equal(showsPost(from, to, { mode: "leads", depths }), true);
      assert.equal(showsPost(from, to, { mode: "root", depths }), false);
      assert.equal(showsPost(from, to, { mode: "all", depths }), true);
    }
    assert.equal(showsPost(owner, [unknown], { mode: "root", depths }), true);
    assert.equal(showsPost(unknown, [session("root")], { mode: "root", depths }), true);
  }
});

test("activity stays visible, hidden posts leave no dividers and name lines remain correct", () => {
  const activity: Event = { seq: 2, id: "work", at: "2026-11-06T10:01:00Z", from: { kind: "engine" }, type: "session.started", body: { session: "deeper", parent: "deep", name: "builder", profile: "sol" } };
  const hidden = post(1, session("worker"), [session("lead")]);
  assert.deepEqual(feedRows([hidden], { kind: "feed" }, [], 1, new Set(), { mode: "leads", depths }), []);
  for (const mode of ["root", "leads", "all"] as const) {
    const rows = feedRows([hidden, activity], { kind: "feed" }, [], 0, new Set(), { mode, depths });
    assert.equal(rows.filter(row => row.kind === "work").length, 1);
  }
  const visible = posts([post(1, session("lead"), [owner]), post(2, session("worker"), []), post(3, session("lead-b"), [owner]), post(4, session("lead-b"), [owner])], "root");
  assert.deepEqual(visible.map(row => [row.key, row.first]), [["p1", true], ["p3", true], ["p4", false]]);
});

test("final targets, carried replies and pending recipients follow the predicate; DMs do not filter", () => {
  const usage = { model: "m", inputTokens: 0, outputTokens: 0, cacheReadTokens: 0, cacheWriteTokens: 0 };
  const ended: Event = { seq: 2, id: "ended", at: "2026-11-06T10:01:00Z", from: { kind: "engine" }, type: "turn.ended", body: { session: "deep", turn: "t", outcome: "completed", usage, final: "done", replies: [{ reply: { kind: "final", target: session("lead"), home: { kind: "feed" } } }] } };
  assert.equal(posts([ended], "root").length, 0);
  assert.equal(posts([ended], "leads").length, 0);
  assert.equal(posts([ended], "all").length, 1);
  const multiple: Event = { ...ended, body: { ...ended.body, replies: [...ended.body.replies!, { reply: { kind: "final", target: owner, home: { kind: "feed" } } }] } };
  assert.equal(posts([multiple], "root").length, 1, "a second final reply target still participates");
  const deepTarget: Event = { ...ended, body: { ...ended.body, session: "lead", replies: [...ended.body.replies!, { reply: { kind: "final", target: session("deep"), home: { kind: "feed" } } }] } };
  assert.equal(posts([deepTarget], "leads").length, 0, "a second final target participates in maximum depth too");
  const carried: Event = { ...ended, body: { ...ended.body, replies: [{ reply: { kind: "final", target: owner, home: { kind: "feed" } }, posted: "event-1" }] } };
  assert.equal(posts([post(1, session("deep"), []), carried], "root").length, 1, "the carried final target is a recipient too");
  const pending = [{ id: 1, at: ended.at, text: "pending", attachments: [], to: [session("deep")], failed: true }];
  assert.equal(feedRows([], { kind: "feed" }, pending, 0, new Set(), { mode: "root", depths }).filter(row => row.kind === "post").length, 1, "pending owner post is always included");
  const dm: Event = { ...post(1, session("deep"), []), type: "post.created", body: { home: { kind: "dm", session: "deep" }, text: "private" } };
  assert.equal(feedRows([dm], { kind: "dm", session: "deep" }, [], 0, new Set(), { mode: "root", depths }).filter(row => row.kind === "post").length, 1);
});

test("localStorage restores each room, defaults to All and tolerates invalid/blocked storage", () => {
  const values = new Map<string, string>();
  const storage = () => ({ getItem: (key: string) => values.get(key) ?? null, setItem: (key: string, value: string) => { values.set(key, value); } });
  assert.equal(loadFeedDepth("a", storage), "all");
  saveFeedDepth("a", "root", storage); saveFeedDepth("b", "leads", storage);
  assert.equal(loadFeedDepth("a", storage), "root"); assert.equal(loadFeedDepth("b", storage), "leads");
  assert.equal(loadFeedDepth("c", storage), "all");
  saveFeedDepth("a", "all", storage); assert.equal(loadFeedDepth("a", storage), "all");
  assert.equal(loadFeedDepth("b", storage), "leads");
  for (const invalid of ["", "Root", "1", "2", "NaN", "{}", "unknown"]) {
    values.set("dyna.feed-depth:a", invalid); assert.equal(loadFeedDepth("a", storage), "all", invalid);
  }
  const blocked = () => { throw new Error("storage blocked"); };
  assert.equal(loadFeedDepth("a", blocked), "all");
  assert.doesNotThrow(() => saveFeedDepth("a", "root", blocked));
});

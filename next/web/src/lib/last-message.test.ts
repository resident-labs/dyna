import { test } from "node:test";
import assert from "node:assert/strict";
import type { Event, EventBody, Principal } from "./contract.gen.ts";
import { ownerMessage, plainLine } from "./last-message.ts";

const owner: Principal = { kind: "owner" }, nora: Principal = { kind: "session", session: "nora" }, milo: Principal = { kind: "session", session: "milo" };
const event = (from: Principal, body: EventBody): Event => ({ seq: 1, id: "1", at: "2026-12-26T10:00:00Z", room: "r", from, ...body });
const post = (from: Principal, text: string, more = {}) => ownerMessage(event(from, { type: "post.created", body: { home: { kind: "feed" }, text, ...more } }));

test("only a message to or from the owner in the room chat counts", () => {
  assert.equal(post(owner, "hi", { mentions: [nora] })?.text, "hi");
  assert.equal(post(nora, "it works")?.text, "it works");
  assert.equal(post(nora, "@user @Milo it works", { mentions: [milo] })?.text, "@user @Milo it works");
  assert.ok(post(nora, "@Milo @user it works", { mentions: [milo] }));
  assert.ok(post(nora, "Hi @user, this is ready. @Milo please review", { mentions: [milo] }));
  assert.equal(post(nora, "please review", { mentions: [milo] }), undefined);
  for (const text of ["@user-guide please review", "@user/pkg is here", "@user.dev hi", "mail me@user please"]) assert.equal(post(nora, text, { mentions: [milo] }), undefined, text);
  assert.equal(post(nora, "@Milo I'll answer @user, you go on", { mentions: [milo] }), undefined);
  assert.equal(post(nora, "@dyna a bug", { rooms: ["r2"] }), undefined);
  assert.equal(post(nora, "a bug", { source: { room: "r2", roomName: "b", sessionName: "Otto" } }), undefined);
  assert.equal(ownerMessage(event(nora, { type: "post.created", body: { home: { kind: "dm", session: "nora" }, text: "psst" } })), undefined);
});

test("a final answer counts when it went to the owner in the room chat and no post carried it", () => {
  const usage = { model: "m", inputTokens: 0, outputTokens: 0, cacheReadTokens: 0, cacheWriteTokens: 0 };
  const ended = (target: Principal, more = {}, final: string | undefined = "done") => ownerMessage(event({ kind: "engine" }, { type: "turn.ended", body: { session: "nora", turn: "t", outcome: "completed", final, usage, replies: [{ reply: { kind: "final", home: { kind: "feed" }, target }, ...more }] } }));
  assert.deepEqual(ended(owner), { seq: 1, at: "2026-12-26T10:00:00Z", from: nora, text: "done" });
  assert.equal(ended(milo), undefined);
  assert.equal(ended(owner, { posted: "ev" }), undefined);
  assert.equal(ended(owner, {}, ""), undefined);
});

test("a message reads as one line of plain words", () => {
  assert.equal(plainLine("@user it's **live** in `main`.\n\n- one\n- [two](https://a.b)"), "It's live in main. · one · two");
  assert.equal(plainLine("I found:\n\n1. one\n2. two"), "I found: one · two");
  assert.equal(plainLine("> old words\n\nYes."), "Yes.");
  assert.equal(plainLine("Before\n\n```visual title=\"x\"\n<b>hi</b>\n```\n\nAfter"), "Before After");
  assert.equal(plainLine("```visual\n<b>only this"), "");
  assert.equal(plainLine("| a | b |\n|---|---|\n| 1 | 2 |"), "a b 1 2");
  assert.equal(plainLine("## Done\n2 * 3 = 6, a_b and __init__"), "Done 2 * 3 = 6, a_b and __init__");
});

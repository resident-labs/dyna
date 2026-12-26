import { test } from "node:test";
import assert from "node:assert/strict";
import { failedRooms, homeRooms } from "./active.ts";
import { Attention } from "./attention.svelte.ts";
import type { Event, EventBody, Principal, RoomSummary } from "./contract.gen.ts";

const event = (seq: number, room: string, body: EventBody): Event => ({ seq, id: String(seq), at: "", room, from: { kind: "owner" }, ...body });
const room = (id: string, working: string[]): RoomSummary => ({ id, name: id, paused: false, created: "", lastRead: 0, waiting: [], working, failed: 0, hostless: 0 });
async function opened(rooms: RoomSummary[]) {
  const original = globalThis.fetch;
  globalThis.fetch = async () => new Response(JSON.stringify({ seq: 1, rooms }));
  const attention = new Attention(() => () => {});
  await attention.open().finally(() => { globalThis.fetch = original; });
  return attention;
}
const failTurn = (seq: number, id: string, session: string) => event(seq, id, { type: "turn.ended", body: { session, turn: "t", outcome: "failed", cause: "model_failed", usage: { model: "m", inputTokens: 0, outputTokens: 0, cacheReadTokens: 0, cacheWriteTokens: 0 } } });

test("Home lists rooms in the rail's order with paused ones last, and a message is fresh until the room is read", async () => {
  const attention = await opened([{ ...room("zeta", []), paused: true }, room("beta", ["b1", "b2"]), room("alpha", [])]);
  const said = (seq: number, id: string, from: Principal) => attention.apply({ ...event(seq, id, { type: "post.created", body: { home: { kind: "feed" }, text: `m${seq}` } }), from });
  said(2, "alpha", { kind: "session", session: "a1" });
  said(3, "beta", { kind: "owner" });
  const rows = () => homeRooms(attention).map(line => [line.room.id, line.working.length, line.last?.text, line.fresh]);
  assert.deepEqual(rows(), [["beta", 2, "m3", false], ["alpha", 0, "m2", true], ["zeta", 0, undefined, false]]);
  attention.apply({ seq: 0, id: "", at: "", from: { kind: "owner" }, type: "conversation.read", body: { room: "alpha", conversation: { kind: "feed" }, seq: 2 } });
  assert.deepEqual(rows()[1], ["alpha", 0, "m2", false]);
});

test("a failed room is one Needs you row, and seeing the room clears it with its rail mark", async () => {
  const attention = await opened([room("a", [])]);
  attention.apply(failTurn(2, "a", "s1"));
  attention.apply(failTurn(3, "a", "s2"));
  assert.deepEqual(failedRooms(attention, () => undefined).map(row => [row.title, row.reason]), [["2 sessions failed", "The provider could not complete that task. Switch to another model or another provider."]]);
  attention.apply({ seq: 0, id: "", at: "", from: { kind: "owner" }, type: "conversation.read", body: { room: "a", conversation: { kind: "feed" }, seq: 3 } });
  assert.deepEqual([attention.failing("a"), failedRooms(attention, () => undefined).length], [0, 0]);
});

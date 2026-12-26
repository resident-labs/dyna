import test from "node:test";
import assert from "node:assert/strict";
import { RoomCommentary } from "./commentary.svelte.ts";
import type { CommentaryItem, TranscriptCommentaryRequest } from "./contract.gen.ts";

const item = (id: string, session: string, seq: number): CommentaryItem => ({ id, session, turn: "t", seq, at: "2026-11-06T10:00:00Z", text: id });
const settle = () => new Promise(resolve => setTimeout(resolve, 20));
function fixture(items: CommentaryItem[]) {
  const server = { items, asked: [] as TranscriptCommentaryRequest[], fail: false };
  const commentary = new RoomCommentary("r", async request => {
    server.asked.push(request);
    if (server.fail) throw new Error("offline");
    const found = server.items.filter(({ seq }) => seq >= request.fromSeq && seq <= (request.throughSeq ?? Infinity));
    const at = request.after ?? 0;
    return { items: found.slice(at, at + 2), ...found.length > at + 2 && { next: at + 2 } };
  }, 1);
  return { server, commentary, ids: () => [...commentary.items.keys()].sort() };
}

test("reads every page of the window, then only the older part it gains", async () => {
  const { server, commentary, ids } = fixture([item("a", "x", 5), item("b", "x", 12), item("c", "y", 14), item("d", "x", 16)]);
  commentary.show(10, Infinity); await settle();
  assert.deepEqual(ids(), ["b", "c", "d"]);
  server.asked.length = 0;
  commentary.show(1, Infinity); await settle();
  assert.deepEqual(ids(), ["a", "b", "c", "d"]);
  assert.deepEqual(server.asked.map(({ fromSeq, throughSeq }) => [fromSeq, throughSeq]), [[1, 10]]);
  commentary.close();
});

test("a change reads from that agent's last comment, and drops one that became the final answer", async () => {
  const { server, commentary, ids } = fixture([item("a", "x", 5), item("b", "y", 9), item("c", "x", 7)]);
  commentary.show(1, Infinity); await settle();
  server.asked.length = 0;
  server.items = [item("a", "x", 5), item("b", "y", 9), item("late", "x", 8)];
  commentary.changed("x"); commentary.changed("x"); await settle();
  assert.deepEqual(ids(), ["a", "b", "late"]);
  assert.deepEqual(server.asked.map(({ fromSeq }) => fromSeq), [7]);
  commentary.close();
});

test("a reconnect reads the window again, and away from the present agents' changes wait", async () => {
  const { server, commentary } = fixture([item("a", "x", 5)]);
  commentary.show(1, 6); await settle();
  server.asked.length = 0;
  commentary.changed("x"); await settle();
  assert.equal(server.asked.length, 0);
  commentary.changed(); await settle();
  assert.deepEqual(server.asked.map(({ fromSeq, throughSeq }) => [fromSeq, throughSeq]), [[1, 6]]);
  commentary.close();
});

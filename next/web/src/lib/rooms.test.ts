import { test } from "node:test";
import assert from "node:assert/strict";
import { APIError } from "./client.ts";
import type { RoomSummary } from "./contract.gen.ts";
import { pauseProblem, railRooms, roomChips, roomLine, roomPill, roomSummary, settingsRooms } from "./rooms.ts";

const room = (overrides: Partial<RoomSummary> = {}): RoomSummary => ({
  id: "room_1", name: "studio", paused: false, created: "2026-12-01T00:00:00Z", lastRead: 0,
  waiting: [], working: [], failed: 0, hostless: 0, ...overrides,
});

test("railRooms hides paused rooms while keeping active ones in order", () => {
  const list = [
    room({ id: "r1", name: "alpha", paused: false }),
    room({ id: "r2", name: "beta", paused: true }),
    room({ id: "r3", name: "gamma", paused: false }),
  ];
  assert.deepEqual(railRooms(list).map(r => r.id), ["r1", "r3"]);
});

test("settingsRooms keeps paused rooms, drops deleting ones, and sorts numerically by name", () => {
  const list = [
    room({ id: "r10", name: "room-10", paused: false }),
    room({ id: "r2", name: "room-2", paused: true }),
    room({ id: "rdel", name: "room-1", deleting: true }),
    room({ id: "r1", name: "archive", paused: true }),
  ];
  assert.deepEqual(settingsRooms(list).map(r => r.id), ["r1", "r2", "r10"]);
});

test("roomChips separate active and paused rooms", () => {
  const active = room({ paused: false });
  const paused = room({ paused: true });
  const activeChip = roomChips.find(c => c.id === "active")!;
  const pausedChip = roomChips.find(c => c.id === "paused")!;
  assert.equal(activeChip.test!(active), true);
  assert.equal(activeChip.test!(paused), false);
  assert.equal(pausedChip.test!(active), false);
  assert.equal(pausedChip.test!(paused), true);
});

test("roomPill marks paused rooms and stays empty for active ones", () => {
  assert.deepEqual(roomPill(room({ paused: true })), { tone: "warning", label: "Paused" });
  assert.equal(roomPill(room({ paused: false })), undefined);
});

test("roomLine describes paused rooms and active room workload", () => {
  assert.equal(roomLine(room({ paused: true, working: ["s1"] })), "Paused · no session starts a new turn");
  assert.equal(roomLine(room()), "Active");
  assert.equal(roomLine(room({ working: ["s1", "s2"], waiting: ["op1"], questions: ["q1"], failed: 1 })), "2 working · 2 waiting · 1 failed");
});

test("roomSummary counts total and paused rooms", () => {
  assert.deepEqual(roomSummary([room({ paused: false }), room({ paused: true }), room({ paused: true })]), { total: 3, paused: 2 });
});

test("pauseProblem surfaces APIError messages and falls back otherwise", () => {
  assert.equal(pauseProblem(new APIError({ code: "forbidden", message: "Not allowed." })), "Not allowed.");
  assert.equal(pauseProblem(new Error("network")), "The room did not change. Try again.");
});

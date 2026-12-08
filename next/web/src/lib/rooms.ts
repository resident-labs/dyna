import { APIError } from "./client.ts";
import type { RoomSummary } from "./contract.gen.ts";
import type { Chip } from "./settings-list.ts";

// Rooms shown in the left rail: paused rooms leave the rail and stay reachable by URL, the command palette, and Settings > Rooms.
export const railRooms = (rooms: readonly RoomSummary[]): RoomSummary[] => rooms.filter(room => !room.paused);

// Rooms listed in Settings > Rooms: every room not being deleted, sorted by name so pausing or resuming a row keeps its place.
export const settingsRooms = (rooms: readonly RoomSummary[]): RoomSummary[] =>
  rooms.filter(room => !room.deleting).sort((a, b) => a.name.localeCompare(b.name, undefined, { numeric: true }));

export const roomChips: Chip<RoomSummary>[] = [
  { id: "all", label: "All" },
  { id: "active", label: "Active", test: room => !room.paused },
  { id: "paused", label: "Paused", test: room => room.paused },
];

export const roomPill = (room: RoomSummary): { tone: "warning"; label: string } | undefined =>
  room.paused ? { tone: "warning", label: "Paused" } : undefined;

// A room row's second line in Settings > Rooms: why a paused room is quiet, or what an active room is doing.
export function roomLine(room: RoomSummary): string {
  if (room.paused) return "Paused · no session starts a new turn";
  const parts: string[] = [];
  if (room.working?.length) parts.push(`${room.working.length.toLocaleString("en")} working`);
  const asks = (room.waiting?.length ?? 0) + (room.questions?.length ?? 0);
  if (asks) parts.push(`${asks.toLocaleString("en")} waiting`);
  if (room.failed) parts.push(`${room.failed.toLocaleString("en")} failed`);
  return parts.length ? parts.join(" · ") : "Active";
}

export function roomSummary(rooms: readonly RoomSummary[]): { total: number; paused: number } {
  return { total: rooms.length, paused: rooms.filter(room => room.paused).length };
}

export const pauseProblem = (error: unknown): string =>
  error instanceof APIError ? error.detail.message : "The room did not change. Try again.";

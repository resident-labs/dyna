import type { Attention } from "./attention.svelte.ts";
import type { RoomSummary } from "./contract.gen.ts";
import { boxReason, count, turnReason } from "./feed.ts";
import type { LastMessage } from "./last-message.ts";

export type RoomLine = { room: RoomSummary; working: string[]; last?: LastMessage; fresh: boolean };
const byName = (attention: Attention) => [...attention.rooms.values()].sort((a, b) => a.name.localeCompare(b.name));

// Home's rooms in the rail's order, so a row never moves while the owner reads, with the paused ones after them.
// A message is fresh until the owner has read the room chat past it; her own never is.
export function homeRooms(attention: Attention): RoomLine[] {
  return [...attention.rooms.values()].sort((a, b) => Number(a.paused) - Number(b.paused)).map(room => {
    const last = attention.last.get(room.id);
    return { room, working: attention.busy(room.id), last, fresh: !!last && last.from.kind !== "owner" && last.seq > room.lastRead };
  });
}

// One Needs you row per room with a failed session. The room's first reason speaks for all of them.
export const failedRooms = (attention: Attention, name: (session: string) => string | undefined) => byName(attention).flatMap(room => {
  const down = attention.down(room.id);
  if (!down.length) return [];
  const [reason, ...others] = new Set(down.map(({ box, cause }) => box ? boxReason(box) : turnReason(cause)));
  return [{ room, title: down.length > 1 ? `${count(down.length, "session")} failed` : `${name(down[0].id) ?? "A session"} failed`,
    reason: reason[0].toUpperCase() + reason.slice(1) + (others.length ? " and more" : "") }];
});

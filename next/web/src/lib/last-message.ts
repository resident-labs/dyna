import type { Event, Principal } from "./contract.gen.ts";
import { namesUser } from "./mentions.ts";

// The newest message between the owner and a room's agents, for the room's row on Home.
export type LastMessage = { seq: number; at: string; from: Principal; text: string };

// The message an event carries to or from the owner in the room chat. What agents write to each other or to another room is
// theirs, so it never fills the row.
export function ownerMessage(event: Event): LastMessage | undefined {
  if (event.type === "post.created") {
    const { home, source, mentions, rooms, text } = event.body;
    if (home.kind !== "feed" || source) return undefined;
    const toOwner = event.from.kind === "owner" || event.from.kind === "session" && (!mentions?.length && !rooms?.length || mentions?.some(({ kind }) => kind === "owner") || namesUser(text));
    return toOwner ? { seq: event.seq, at: event.at, from: event.from, text } : undefined;
  }
  if (event.type !== "turn.ended" || !event.body.final) return undefined;
  const answered = event.body.replies?.some(({ reply, posted }) => reply.kind === "final" && !posted && (reply.home?.kind ?? "feed") === "feed" && reply.target?.kind === "owner");
  return answered ? { seq: event.seq, at: event.at, from: { kind: "session", session: event.body.session }, text: event.body.final } : undefined;
}

// A message as one line of plain words: quotes, code blocks and drawings are left out, and Markdown's marks go.
export function plainLine(text: string): string {
  return text
    .replace(/^ {0,3}(`{3,}|~{3,})[^\n]*\n[\s\S]*?(?:^ {0,3}\1[`~]*[ \t]*$|(?![\s\S]))/gm, "")
    .replace(/^[ \t]*>.*$/gm, "")
    .replace(/^[ \t]*\|?[ \t:|-]*-{3,}[ \t:|-]*$/gm, "")
    .replace(/^[ \t]*(?:#{1,6}|[-*+]|\d+[.)])[ \t]+/gm, "")
    .replace(/!?\[([^\]\n]*)\]\([^)\s]*\)/g, "$1")
    .replace(/\*\*|`+/g, "")
    .replace(/[ \t]*\|[ \t]*/g, " ")
    .replace(/\s+/g, " ").trim()
    .replace(/^@user[,:]?\s+(\S)/, (_, first: string) => first.toUpperCase())
    .slice(0, 240);
}

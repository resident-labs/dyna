// Ported from T3 Code (apps/web/src/components/chat/MessagesTimeline.logic.ts), MIT License, Copyright (c) 2026 T3 Tools Inc. See next/third_party/t3code/LICENSE.
import type { ActivityKind, EngineRestarted, Event, JSONData, ToolFinished, TranscriptInput, TranscriptItem, TranscriptTurn } from "./contract.gen.ts";
import { engineRestartText } from "./engine-restarted.ts";
import { decodeEvent } from "./event.ts";
import { causes, formatTime } from "./feed.ts";

export function pendingStartBrief(brief: string | undefined, turns: TranscriptTurn[]): string | undefined {
  return brief && !turns.some(turn => turn.inputs?.some(input => input.type === "session.started")) ? brief : undefined;
}

// Dyna: Someone's words are a message, an incoming feed message carries its service/author as outside text, and an engine notice is one plain line.
export type TimelineFeed = { service: string; author: string; data?: JSONData };
export type TimelineInput =
  | { kind: "message" | "line" | "failed"; text: string; restart?: EngineRestarted }
  | { kind: "feed"; text: string; feed: TimelineFeed };
const line = (text: string) => ({ kind: "line" as const, text });

function eventInput(event: Event): TimelineInput | undefined {
  switch (event.type) {
    case "discord.message": return { kind: "message", text: `Discord · ${event.body.author} · #${event.body.channelName}\n${[event.body.history, event.body.text, event.body.richContent, ...(event.body.attachments ?? []).map(file => `${file.name} (${file.size} bytes): ${file.url}`)].filter(Boolean).join("\n\n")}` };
    case "service.message": return {
      kind: "feed",
      text: event.body.text,
      feed: {
        service: event.body.service,
        author: event.body.author,
        ...(event.body.data !== undefined && event.body.data !== null ? { data: JSON.stringify(event.body.data) } : {}),
      },
    };
    case "session.started": return event.body.brief ? { kind: "message", text: event.body.brief } : line("Session started");
    case "turn.ended": {
      const { outcome, final, cause, error } = event.body;
      if (outcome === "failed") return { kind: "failed", text: `Turn failed: ${cause ? causes[cause] : error || "no reason was given"}` };
      if (final) return { kind: "message", text: final };
      return line(outcome === "stopped" ? "Stopped with no reply" : "Finished with no reply");
    }
    case "checkin.due": return line(`Check-in on ${event.body.children?.length ?? 0} stalled ${event.body.children?.length === 1 ? "session" : "sessions"}`);
    case "session.failed": return { kind: "failed", text: `${event.body.failures?.map(failure => failure.name).join(", ") || "A session"} failed` };
    case "shell.job.ended": return line(`Background job ${event.body.description || event.body.job} ended`);
    case "shell.job.running": return line(`Background job ${event.body.description || event.body.job} still running`);
    case "github.pr.opened": return line(`PR opened: ${event.body.url}`);
    case "goal.set": return line(`Goal ${event.body.goal} set: ${event.body.text}`);
    case "session.profile_changed": return line(`Model changed to ${event.body.profile}`);
    case "session.restarted": return line(event.body.imageUpdated ? "Box image updated" : event.body.stopped || event.body.refreshed ? "Box restarted" : "Box replaced");
    case "session.closed": return line(`Session ${event.body.session} closed`);
    case "engine.restarted": return { ...line(engineRestartText(event.body)), restart: event.body };
    case "host.disk_low": return line(`Host ${event.body.host} is low on disk`);
    case "account.failed": return line(`${event.body.name || "An account"} needs a new sign-in`);
    case "op.decided": case "op.ran": return line(`Operation ${event.body.id}: ${event.body.state}`);
    case "hook.due": return line(`Subscription ${event.body.subscription} is due`);
    case "hook.digest": return line(`Subscription ${event.body.subscription} gathered ${(event.body.events?.length ?? 0) + (event.body.more ?? 0)} events`);
    case "hook.finished": {
      const { subscription, result, exitCode, cause } = event.body;
      return { kind: result === "failed" ? "failed" : "line", text: `Subscription ${subscription} ${result}${cause ? `: ${causes[cause]}` : `, exit code ${exitCode}`}` };
    }
    case "notice.posted": case "session.notice": return line(event.body.text);
  }
  return undefined;
}

// Transcript inputs carry non-post event bodies as JSON. Decode the complete body once here. A long body waits for its
// whole text, and any type this build does not know says what it is.
export function timelineInput(input: TranscriptInput, full?: string): TimelineInput {
  if (input.type === "post.created" || input.type === "question.answered") return { kind: "message", text: full ?? input.text };
  const neutral = line(`Event: ${input.type}`);
  if (input.more && full === undefined) return input.type === "turn.ended" ? { kind: "message", text: "" } : input.type === "session.started" ? line("Session started") : input.type === "service.message" ? line("Loading feed message…") : neutral;
  try {
    const event = decodeEvent({ id: input.id, seq: input.seq, room: input.room, at: input.at, from: input.from, type: input.type, body: JSON.parse(full ?? input.text) });
    return (event && eventInput(event)) ?? neutral;
  } catch { return neutral; }
}
export const timelineInputText = (input: TranscriptInput, full?: string): string => {
  const shown = timelineInput(input, full);
  return shown.kind === "feed" ? `${shown.feed.service} · ${shown.feed.author}${shown.text ? `: ${shown.text}` : ""}` : shown.text;
};

// Dyna: A steer is an input that a running turn read, so it reads as one.
export function steerInput(item: TranscriptItem): TranscriptInput {
  return { id: item.event ?? item.id, seq: item.seq ?? 0, room: item.room ?? "", at: item.at, from: item.from ?? { kind: "engine" }, type: item.type ?? "post.created", text: item.text ?? "", more: item.more, data: item.data, dataRef: item.dataRef, dataAttachment: item.dataAttachment, attachments: item.attachments };
}

import { stepTitle, titleOf, type StepKind } from "./steps.ts";

// Ported from T3 Code (apps/web/src/components/chat/MessagesTimeline.logic.ts), MIT License, Copyright (c) 2026 T3 Tools Inc. See next/third_party/t3code/LICENSE.
// Dyna: A steer sits between the work it split, and the work after it folds under its own row, so each segment opens on
// its own. Back-to-back steers split once, after the last of them.
export type TimelineSegment = { id: string; steers: TranscriptItem[]; items: TranscriptItem[] };
export function timelineSegments(turn: string, items: TranscriptItem[]): TimelineSegment[] {
  const segments: TimelineSegment[] = [{ id: turn, steers: [], items: [] }];
  for (const item of items) {
    const last = segments[segments.length - 1];
    if (item.kind !== "steer") last.items.push(item);
    else if (last.steers.length && !last.items.length) last.steers.push(item);
    else segments.push({ id: item.id, steers: [item], items: [] });
  }
  return segments;
}

// Dyna: A running turn's working line. It reads the kind of the session's live activity, which the sidebar's label comes with, and names a compaction. No kind, as from an older engine, is plain work.
export function workingLine(started: string, now: number, kind?: ActivityKind): string {
  const duration = now - Date.parse(started);
  const time = formatTimelineDuration(duration);
  if (kind === "compaction") return `Compacting the conversation… ${time}`;
  if (kind === "model_wait") return `waiting for model · ${time}`;
  const elapsed = Math.floor(duration / 1000);
  return elapsed < 1 ? "Working…" : `Working for ${formatTimelineDuration(elapsed * 1000)}`;
}

// Dyna: A compaction is one quiet line in its turn, however it came about.
export function compactionNote({ tokens }: Pick<TranscriptItem, "tokens">): string {
  return tokens ? `Compacted the conversation at ${Math.round(tokens / 1000)}k tokens` : "Compacted the conversation";
}

// Dyna: A failed attempt is one quiet line. The harness names the failure when it recorded one.
export function attemptFailedNote({ errorName }: Pick<TranscriptItem, "errorName">): string {
  return errorName ? `Attempt failed (${errorName}), retried` : "Attempt failed, retried";
}

// Dyna: A long turn can read hundreds of GitHub and git events. Two or more in a row are one row with their count and span.
export type InputRun = { kind: "input"; input: TranscriptInput } | { kind: "events"; id: string; count: number; from: string; to: string };
const engineEvent = (input: TranscriptInput) => input.type.startsWith("github.") || input.type.startsWith("git.");
export function foldInputRuns(inputs: TranscriptInput[]): InputRun[] {
  const runs: InputRun[] = [];
  for (let start = 0; start < inputs.length;) {
    let end = start + 1;
    if (engineEvent(inputs[start])) while (end < inputs.length && engineEvent(inputs[end])) end++;
    if (end - start > 1) runs.push({ kind: "events", id: "events:" + inputs[start].id, count: end - start, from: inputs[start].at, to: inputs[end - 1].at });
    else runs.push({ kind: "input", input: inputs[start] });
    start = end;
  }
  return runs;
}
export const engineEventsNote = ({ count, from, to }: { count: number; from: string; to: string }): string => `${count} engine events, ${formatTime(from)} to ${formatTime(to)}`;

// Dyna: Transcript items already arrive in timeline order, and posts can belong to a tool.
// An advisor call that has its result is followed by the advisor's answer as a message, which stays in view between work groups.
export type TimelineGroup = { kind: "work"; id: string; items: TranscriptItem[] } | { kind: "item" | "posts" | "advice"; id: string; item: TranscriptItem };
export function deriveTimelineGroups(items: TranscriptItem[]): TimelineGroup[] {
  const result: TimelineGroup[] = [];
  for (const item of items) {
    const last = result.at(-1);
    if (item.kind === "tool" || item.kind === "thinking") {
      if (last?.kind === "work") last.items.push(item);
      else result.push({ kind: "work", id: item.id, items: [item] });
    } else result.push({ kind: "item", id: item.id, item });
    if (item.kind === "tool" && ((item.posts?.length ?? 0) > 0 || item.postsOmitted)) {
      result.push({ kind: "posts", id: "posts:" + item.id, item });
    }
    if (item.kind === "tool" && item.ended && item.output && titleOf(item).kind === "advisor") result.push({ kind: "advice", id: "advice:" + item.id, item });
  }
  return result;
}

// Dyna: The transcript holds complete harness records, so a thought is finished once it appears. Only a tool call has
// a separate end: its result, which sets ended.
export function timelineItemRunning(item: TranscriptItem, turnEnded: boolean): boolean {
  return !turnEnded && item.kind === "tool" && !item.ended;
}

// Dyna: A parallel batch writes its results together, once every call has ended. The engine passes on each call that ends
// sooner, and until its result arrives the call reads as ended after that duration.
export function withFinished(items: TranscriptItem[], finished?: ReadonlyMap<string, ToolFinished>): TranscriptItem[] {
  if (!finished?.size) return items;
  return items.map(item => {
    const done = item.kind === "tool" && !item.ended ? finished.get(item.id) : undefined;
    return done ? { ...item, ended: new Date(Date.parse(item.at) + done.durationMs).toISOString(), failed: item.failed || done.failed } : item;
  });
}

// Dyna: In a finished turn, each work group collapses in place to its tool count (or thought count when there are no tools)
// and its wall-clock span, so narration texts stay in view in their real order around the work they refer to.
export function workFoldLabel(items: TranscriptItem[]): string {
  const tools = items.filter(item => item.kind === "tool").length;
  const label = tools ? `${tools} ${tools === 1 ? "tool call" : "tool calls"}` : `${items.length} ${items.length === 1 ? "thought" : "thoughts"}`;
  let start = Infinity, end = -Infinity;
  for (const item of items) {
    const at = Date.parse(item.at);
    if (Number.isFinite(at)) { start = Math.min(start, at); end = Math.max(end, at); }
    const done = item.ended ? Date.parse(item.ended) : NaN;
    if (Number.isFinite(done)) end = Math.max(end, done);
  }
  return Number.isFinite(start) && end > start ? `${label} · ${formatTimelineDuration(end - start)}` : label;
}

// Dyna: The transcript holds a session's own posts: nested under their tool call, or sent from a shell at the end of the items.
export function ownPost(item: TranscriptItem, session: string): boolean {
  return item.kind === "post" && item.from?.kind === "session" && item.from.session === session;
}

// Dyna: A turn's last message stands for it in the minimap. It can be a post that ended the turn.
// Text and a tool's posts arrive in order. Their times come from different clocks, so only a post from a shell, which
// sorts after every item, is placed by its time; equal times keep item order.
export function finalTimelineItem(items: TranscriptItem[], session: string): TranscriptItem | undefined {
  let final: TranscriptItem | undefined;
  for (const item of items) {
    for (const candidate of [item, ...(item.posts ?? [])]) {
      if (candidate.kind !== "text" && !ownPost(candidate, session)) continue;
      if (item.kind !== "post" || !final || !(Date.parse(candidate.at) < Date.parse(final.at))) final = candidate;
    }
  }
  return final;
}

// Hold back the DM event window before the first transcript result. On failure (null), keep its posts readable.
// An agent's own post can land while an owner's message still waits, so only inputs advance the history boundary.
export function timelineTailPosts<Post extends { id: string; seq: number; at: string }>(posts: Post[], turns: TranscriptTurn[] | null | undefined, liveTurn?: string): { post: Post; queued: boolean }[] {
  if (turns === undefined) return [];
  if (turns === null) return posts.map(post => ({ post, queued: false }));
  const newest = turns.at(-1);
  const started = newest ? Date.parse(newest.started) : -Infinity;
  // The live turn or its steers may not be in the transcript yet. Show unmatched posts plainly in that case.
  const covered = (!liveTurn || liveTurn === newest?.id) && !newest?.mandatoryItems;
  const held = new Set<string>();
  let lastInput = 0;
  for (const turn of turns) {
    for (const input of turn.inputs ?? []) { held.add(input.id); lastInput = Math.max(lastInput, input.seq); }
    for (const item of turn.items ?? []) for (const entry of [item, ...(item.posts ?? [])]) held.add(entry.event ?? entry.id);
  }
  return posts.filter(post => post.seq > lastInput && !held.has(post.id))
    .map(post => ({ post, queued: covered && Date.parse(post.at) > started }));
}

// Dyna: A post names its destination only when it left the DM on screen.
export function postDestination(item: TranscriptItem, session: string, room: string, roomName: string, sessionName: (id: string) => string): string | undefined {
  if (item.home?.kind === "dm") return item.home.session && item.home.session !== session ? sessionName(item.home.session) : undefined;
  if (item.home?.kind === "feed" && item.room !== room) return "another room";
  // A feed post reaches the sessions it names, so they lead and the feed it sits in follows.
  if (item.home?.kind === "feed") return item.mentions?.length ? `${item.mentions.map(sessionName).join(", ")} in #${roomName}` : `#${roomName}`;
  return undefined;
}

// Dyna: One item is not a group, so it shows with no heading to open first. A script stays a group of its own actions,
// under the heading that counts them. Thoughts alone fold under one heading; with tools, they fold beside the summary.
export type WorkLayout = "single" | "thoughts" | "mixed";
export function workLayout(items: TranscriptItem[]): WorkLayout {
  if (items.length === 1 && items[0].tool !== "codemode") return "single";
  return items.every(item => item.kind === "thinking") ? "thoughts" : "mixed";
}

// Ported from T3 Code (packages/client-runtime/src/work-log/presentation.ts), MIT License, Copyright (c) 2026 T3 Tools Inc. See next/third_party/t3code/LICENSE.
// Dyna: Transcript tools have no T3 source or integration metadata.
export function summarizeWork(items: TranscriptItem[]): string {
  const tools = items.filter(item => item.kind === "tool");
  if (!tools.length) return `${items.length} ${items.length === 1 ? "thought" : "thoughts"}`;
  const groups = new Map<StepKind, number>();
  let scripts = 0;
  for (const item of tools) {
    if (item.tool === "codemode" && !item.calls?.length) { scripts++; continue; }
    const kinds = item.tool === "codemode" ? item.calls!.map(call => stepTitle({ tool: call.tool, label: call.target ?? "" }).kind) : [titleOf(item).kind];
    // Listing and fetching read as tools, so they share one label rather than repeat it.
    for (const kind of kinds) {
      const group = kind === "list" || kind === "fetch" ? "tool" : kind;
      groups.set(group, (groups.get(group) ?? 0) + 1);
    }
  }
  const selected = [...groups].map(([kind, count], index) => ({ kind, count, index }));
  const labels = selected.map(({kind, count}) => {
    const plural = count === 1 ? "" : "s";
    if (kind === "run") return `Ran ${count} command${plural}`;
    if (kind === "edit") return `Edited ${count} file${plural}`;
    if (kind === "write") return `Wrote ${count} file${plural}`;
    if (kind === "read") return `Read ${count} file${plural}`;
    if (kind === "advisor") return "Asked the advisor";
    if (kind === "search") return `Searched code ${count} ${count === 1 ? "time" : "times"}`;
    return `Used ${count} tool${plural}`;
  });
  if (scripts) labels.push(`Ran ${scripts} script${scripts === 1 ? "" : "s"}`);
  const sentence = labels.map((label, index) => index ? label[0].toLowerCase() + label.slice(1) : label);
  return sentence.length < 3 ? sentence.join(" and ") : `${sentence.slice(0, -1).join(", ")}, and ${sentence.at(-1)}`;
}

// Dyna: Continuations can repeat tools and their posts in a separate page. A post's index is the index of the first item that
// began after it was sent, so at an equal index it stands before the item, and posts of one index go in the order sent.

export function mergeTimelineItems(existing: TranscriptItem[], incoming: TranscriptItem[]): TranscriptItem[] {
  const byId = new Map(existing.map(item => [item.id, item]));
  for (const item of incoming) byId.set(item.id, item);
  const items = [...byId.values()];
  const nested = new Set(items.flatMap(item => (item.posts ?? []).map(post => post.event || post.id)));
  return items.filter(item => item.kind !== "post" || !nested.has(item.event || item.id)).sort((a, b) => (a.index ?? 0) - (b.index ?? 0) || Number(b.kind === "post") - Number(a.kind === "post") || (a.seq ?? 0) - (b.seq ?? 0));
}

// Dyna: A refresh can race an in-flight input continuation.
export function mergeTimelineInputs(existing: TranscriptInput[], incoming: TranscriptInput[]): TranscriptInput[] {
  return [...new Map([...existing, ...incoming].map(input => [input.id, input])).values()].sort((a, b) => a.seq - b.seq);
}

// Ported from T3 Code (packages/shared/src/orchestrationTiming.ts), MIT License, Copyright (c) 2026 T3 Tools Inc. See next/third_party/t3code/LICENSE.
export function formatTimelineDuration(durationMs: number): string {
  if (!Number.isFinite(durationMs) || durationMs < 0) return "0ms";
  if (durationMs < 1_000) return `${Math.max(1, Math.round(durationMs))}ms`;
  if (durationMs < 10_000) return `${Math.round(durationMs / 100) / 10}s`;
  const totalSeconds = Math.round(durationMs / 1_000);
  if (totalSeconds < 60) return `${totalSeconds}s`;
  const hours = Math.floor(totalSeconds / 3_600);
  const minutes = Math.floor((totalSeconds % 3_600) / 60);
  const seconds = totalSeconds % 60;
  const parts: string[] = [];
  if (hours > 0) parts.push(`${hours}h`);
  if (minutes > 0) parts.push(`${minutes}m`);
  if (seconds > 0) parts.push(`${seconds}s`);
  return parts.join(" ");
}

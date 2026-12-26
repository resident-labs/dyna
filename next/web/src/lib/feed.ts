import { sourceLabel } from "./source.ts";
import { showsPost, type FeedDepthFilter } from "./feed-depth.ts";
import { namesUser } from "./mentions.ts";
import type { JSONData, Attachment, BoxState, Card, Conversation, Event, FailureCause, Principal, PrSummary, PostSource, Question, WorkflowVia } from "./contract.gen.ts";
import type { BoxFailure } from "./status.ts";
import type { PendingReason } from "./event.ts";
import type { Request } from "./room.svelte.ts";
import { causes, notice, subject, summaryOrder, wake, type Notice } from "./notices.ts";

export type Row =
  | { kind: "post"; discordAuthor?: string; key: string; from: Principal; at: string; text: string; data?: JSONData; dataAttachment?: number | null; attachments: Attachment[]; first: boolean; to: Principal[]; rooms?: string[]; source?: PostSource | null; target?: string; pending?: Pending; via?: WorkflowVia; aside?: Aside }
  // A plain line for what the owner did to a session or the room; notice gives its words.
  | { kind: "notice"; key: string; event: Event; resumedAt?: string }
  | { kind: "failed"; key: string; seq: number; session: string; at: string; label: "Turn failed" | "Failed" | "Could not start" | "Could not close" | "Stopped unexpectedly"; cause: string; wrap?: true }
  | { kind: "more-failures"; key: string; failures: Extract<Row, { kind: "failed" }>[] }
  // inputs are the events that woke the row's turns, as far as the window holds them.
  | { kind: "work"; key: string; events: Event[]; inputs: Event[]; failedSessions: string[]; until?: string }
  | { kind: "request"; key: string; at: string; request: Request }
  | { kind: "question"; key: string; at: string; question: Question }
  | { kind: "day"; key: string; at: string }
  | { kind: "new"; key: string };

// An owner's post the engine has not confirmed yet, with its mentions as sessions.
// seq confirms server acceptance even while its live post event is still in flight.
export type Pending = { id: number; at: string; text: string; data?: JSONData; attachments: Attachment[]; to: Principal[]; rooms?: string[]; failed: boolean; seq?: number };

// What "Include commentary" adds to the feed: a DM with the session dm, or without it an agent's words while it worked.
export type Aside = { dm?: string };
// An agent's text between its tools. seq is the room event right before it.
export type Comment = { id: string; session: string; at: string; seq: number; text: string };

type Name = (session: string) => string;
// Rows hold events and word them when drawn, so building rows needs no session names.
const unnamed = { name: (session: string) => session };

// Why a box or a request failed, in the owner's words. Repeated start failures in the feed include the actual error.
// Why a failed or lost box stopped, to follow "Failed". A box's cause is known from its event; without it, the state says what it can.
export const boxReason = ({ box, cause }: BoxFailure): string => {
  const reason = cause ? causes[cause] : box === "lost" ? "stopped unexpectedly" : "could not start";
  return reason[0].toLowerCase() + reason.slice(1);
};

// Why a session's last turn failed, to follow "failed".
export const turnReason = (cause?: FailureCause): string => {
  if (cause === "model_failed") return causes.model_failed;
  const reason = cause ? causes[cause] : "the last turn failed";
  return reason[0].toLowerCase() + reason.slice(1);
};

// A box's state in owner terms, in About and on a machine's session list.
export const boxWords: Record<BoxState, string> = {
  pending: "Starting", creating: "Starting", starting: "Starting", ready: "Ready", stopped: "Asleep",
  closing: "Closing", deleted: "Deleted", failed: "Failed", lost: "Stopped unexpectedly",
};

// Why a pending box waits, in place of "Starting" on its session's line and in About.
export const waits: Record<PendingReason, string> = {
  cpu: "Waiting for CPU", memory: "Waiting for memory", disk: "Waiting for disk space", "room-limit": "Room limit",
  "no-ready-host": "Waiting for a host", "room-host": "No host takes this room", "invalid-size": "Unknown box size",
  "pool-node": "Waiting for a node", "pool-failed": "The pool could not add a node",
  gpu: "Waiting for GPU memory", "no-gpu": "No host has a GPU",
};

// A box's failed row, in the feed and at the end of a DM. A stopped box with a cause may still start, so it has not failed.
export const boxRow = (box: BoxState, cause?: FailureCause, reason?: string) => ({
  label: cause === "remove_failed" || cause === "archive_failed" ? "Could not close" as const : box === "lost" ? "Stopped unexpectedly" as const : box === "failed" ? "Failed" as const : "Could not start" as const,
  cause: cause === "start_failed" && reason ? reason : cause ? causes[cause] : box === "failed" ? "Could not start" : "",
});

const sameHome = (a: Conversation, b: Conversation) => a.kind === b.kind && (a.session ?? "") === (b.session ?? "");
const sameAuthor = (a: Principal, b: Principal) => a.kind === b.kind && a.session === b.session;

// Builds the rows of one conversation. Posts and final answers become post rows, a
// failed turn and a request are each their own row, and all other events between them fold into one work row.
// A request's decision and run update its row, so they never show twice.
// Pending owner posts follow as post rows, so they group like the posts that replace them.
// A day row comes before the first row of each local day, so a new day also starts a new name line.
// With the owner's read position (since), a New row comes before the first later post or failed row by someone else.
// Structured workflow data is separate from text; JSON-looking text remains a normal post.
export function feedRows(events: Event[], home: Conversation, pending: Pending[] = [], since = 0, retainedRequests: ReadonlySet<string> = new Set(), depth?: FeedDepthFilter, comments: Comment[] = []): Row[] {
  const rows: Row[] = [];
  let work: Event[] = [];
  let deferred: Row[] = [];
  const turns = new Map<string, { session: string; at: string; posted: boolean; significant: boolean; events: Event[] }>();
  const turnRequests = new Map<string, string>();
  // Rows are in seq order, and a work row placed after a post can have begun the day before it, so a day row comes only at the
  // first row of a day not shown yet: a day row never repeats, and its key stays unique.
  const days = new Set<string>();
  const requests = new Map<string, Extract<Row, { kind: "request" }>>();
  const questions = new Map<string, Extract<Row, { kind: "question" }>>();
  const byId = new Map(events.map(event => [event.id, event]));
  const decided = new Set(events.flatMap(event => event.type === "op.decided" ? [event.body.id] : []));
  const dated = (at: string) => {
    const day = new Date(at).toDateString();
    if (!days.has(day)) rows.push({ kind: "day", key: `d${day}`, at });
    days.add(day);
  };
  let unread = since > 0;
  const fresh = (seq: number, from: Principal) => {
    if (unread && seq > since && from.kind !== "owner") { rows.push({ kind: "new", key: "new" }); unread = false; }
  };
  // until is the end of a turn that answers or fails in its own row, so the work row above it still knows when the work ended.
  const flush = (until?: string) => {
    if (work.length) { dated(work[0].at); rows.push({ kind: "work", key: `w${work[0].seq}`, events: work, inputs: work.flatMap(event => event.type === "turn.started" ? (event.body.inputs ?? []).flatMap(id => byId.get(id) ?? []) : []), failedSessions: deferred.flatMap(row => row.kind === "failed" ? [row.session] : []), ...until && { until } }); }
    work = [];
    let failures = 0;
    let more: Extract<Row, { kind: "more-failures" }> | undefined;
    for (const row of deferred) {
      if (row.kind === "notice") dated(row.event.at);
      else if (row.kind === "request") dated(row.at);
      else if (row.kind === "failed") {
        dated(row.at); fresh(row.seq, { kind: "session", session: row.session });
        if (++failures > 5) {
          if (!more) { more = { kind: "more-failures", key: `more-${row.key}`, failures: [] }; rows.push(more); }
          more.failures.push(row);
          continue;
        }
      }
      rows.push(row);
    }
    deferred = [];
  };
  // A post to other people, its mentions or a final reply's target, starts a new run with its own name line. The owner's
  // own posts stay one run when their text already names whom each goes to.
  const post = (key: string, seq: number, from: Principal, at: string, text: string, attachments: Attachment[], to: Principal[] = [], pending?: Pending, source?: PostSource | null, target?: string, data?: JSONData, dataAttachment?: number | null, via?: WorkflowVia | null, rooms: string[] = [], aside?: Aside) => {
    // Filter only posts, before grouping and dividers. Activity and other non-post rows always remain.
    // A DM is always the owner's own conversation, so every audience includes it.
    if (home.kind === "feed" && !aside?.dm && !showsPost(from, to, depth)) return;
    flush();
    dated(at);
    // The feed's read position says nothing about a DM or a comment.
    if (!aside) fresh(seq, from);
    const previous = rows.at(-1);
    const moved = (from.kind !== "owner" || to.length > 0 && !text.includes("@")) && previous?.kind === "post" && (previous.to.length !== to.length || (previous.rooms ?? []).join() !== rooms.join() || previous.to.some((target, i) => !sameAuthor(target, to[i])));
    const first = previous?.kind !== "post" || !sameAuthor(previous.from, from) ||
      !previous.aside !== !aside || previous.aside?.dm !== aside?.dm || previous.source?.room !== source?.room || previous.target !== target || previous.via?.run !== via?.run || previous.via?.node !== via?.node || previous.via?.label !== via?.label || moved;
    rows.push({ kind: "post", key, from, at, text, data, dataAttachment, attachments, first, to, source, target, ...pending && { pending }, ...via && { via }, ...rooms.length && { rooms }, ...aside && { aside } });
  };
  // A post that carried a final reply goes to that reply's target too. The engine records this at the turn's end, later
  // than the post, so the targets are gathered first.
  const carried = new Map<string, Principal[]>();
  for (const event of events) {
    if (event.type !== "turn.ended") continue;
    for (const { reply, posted } of event.body.replies ?? []) {
      if (posted && reply.target) carried.set(posted, [...carried.get(posted) ?? [], reply.target]);
    }
  }
  const waiting = [...comments].sort((a, b) => a.seq - b.seq || Date.parse(a.at) - Date.parse(b.at));
  const comment = ({ id, session, at, seq, text }: Comment) => post(`c${id}`, seq, { kind: "session", session }, at, text, [], [], undefined, undefined, undefined, undefined, undefined, undefined, [], {});
  for (const event of events) {
    while (waiting.length && waiting[0].seq < event.seq) comment(waiting.shift()!);
    // A question to the owner stands in the feed where it was asked, and its answer updates that row. The DM draws its own.
    if (home.kind === "feed" && event.type === "question.asked") {
      flush();
      dated(event.at);
      fresh(event.seq, event.from);
      const row = { kind: "question" as const, key: `q${event.seq}`, at: event.at, question: { ...event.body, room: event.room ?? "", state: "pending" as const, asked: event.at } };
      questions.set(event.body.id, row);
      rows.push(row);
      continue;
    }
    if (home.kind === "feed" && (event.type === "question.answered" || event.type === "question.withdrawn")) {
      const row = questions.get(event.body.id);
      if (row) row.question = event.type === "question.answered" ? { ...row.question, state: "answered", answer: event.body.answer, answered: event.at } : { ...row.question, state: "withdrawn" };
      continue;
    }
    // The notice catalog says which events the feed shows and which stand in a row of their own.
    const said = notice(event, unnamed);
    if (!said?.feed) continue;
    const firstAt = work[0]?.at ?? (deferred[0]?.kind === "notice" ? deferred[0].event.at : deferred[0]?.kind === "failed" || deferred[0]?.kind === "request" ? deferred[0].at : undefined);
    if (firstAt && new Date(firstAt).toDateString() !== new Date(event.at).toDateString()) flush();
    if (event.type === "discord.message") {
      if (home.kind === "feed") {
        const b = event.body;
        post(`p${event.seq}`, event.seq, event.from, event.at, [b.history, b.text, b.richContent, ...(b.attachments ?? []).map(file => `${file.name} (${file.size} bytes): ${file.url}`)].filter(Boolean).join("\n\n"), [], []);
        const row = rows.at(-1);
        if (row?.kind === "post") { row.discordAuthor = `Discord · ${b.author} · #${b.channelName}`; row.first = true; }
      }
      continue;
    }
    if (event.type === "post.sent") {
      if (home.kind === "feed") post(`p${event.seq}`, event.seq, event.from, event.at, event.body.text, [], [], undefined, undefined, sourceLabel(event.body.target));
      continue;
    }
    if (event.type === "post.created") {
      const mentions = event.body.mentions ?? [];
      const replied = (carried.get(event.id) ?? []).filter(target => !mentions.some(mention => sameAuthor(mention, target)));
      // The engine sends @user to the owner but keeps only sessions in mentions. In a post from another room it names nobody here.
      const toOwner: Principal[] = home.kind === "feed" && event.from.kind === "session" && !event.body.source && namesUser(event.body.text)
        && ![...mentions, ...replied].some(target => target.kind === "owner") ? [{ kind: "owner" }] : [];
      if (sameHome(event.body.home, home)) {
        for (const turn of turns.values()) if (turn.session === event.from.session) turn.posted = true;
        post(`p${event.seq}`, event.seq, event.from, event.at, event.body.text, event.body.attachments ?? [], [...toOwner, ...mentions, ...replied], undefined, event.body.source, undefined, event.body.data, event.body.dataAttachment, event.body.via, event.body.rooms ?? []);
      } else if (home.kind === "feed" && depth?.commentary && event.body.home.kind === "dm") {
        post(`p${event.seq}`, event.seq, event.from, event.at, event.body.text, event.body.attachments ?? [], [], undefined, event.body.source, undefined, event.body.data, event.body.dataAttachment, event.body.via, [], { dm: event.body.home.session });
      }
      continue;
    }
    // A decision can come from a session outside a DM, so it updates the request's row before the DM filter.
    if (event.type === "op.decided" || event.type === "op.ran") {
      const turn = turns.get(turnRequests.get(event.body.id) ?? "");
      if (turn && event.type === "op.decided") { turn.events.push(event); continue; }
      const row = requests.get(event.body.id);
      if (row) row.request = { ...row.request, ...event.body };
      else if (event.type === "op.decided" && home.kind === "feed") work.push(event);
      continue;
    }
    const session = said.session;
    if (event.type === "turn.started") {
      if (home.kind !== "dm" || session === home.session) turns.set(event.body.turn, { session: event.body.session, at: event.at, posted: false, significant: false, events: [event] });
      continue;
    }
    // A job, a request, a tool error, a compaction and a prompt update belong to their session's open turn, so they show in
    // its row even when the turn's post came first, and a turn that met them keeps its row.
    if (event.type === "shell.job.ended" || event.type === "op.requested" || event.type === "tool.failed" || event.type === "session.compacted" || event.type === "session.prompt_updated") {
      const entry = [...turns].find(([, turn]) => turn.session === session);
      let claimed = false;
      if (entry) {
        const [id, turn] = entry;
        turn.significant = true;
        if (event.type !== "op.requested" || (decided.has(event.body.id) && !retainedRequests.has(event.body.id))) {
          turn.events.push(event);
          if (event.type === "op.requested") turnRequests.set(event.body.id, id);
          claimed = true;
        }
      }
      if (claimed) continue;
      // A job without an open turn stays in the work buffer below.
    }
    if (home.kind === "dm" && subject(event) !== home.session) continue;
    if (said.row) {
      const previous = deferred.at(-1);
      // A failed or lost box shows as a failed row with its cause in the owner's words.
      if (event.type === "box.changed") deferred.push({ kind: "failed", key: `f${event.seq}`, seq: event.seq, session: event.body.session, at: event.at, ...boxRow(event.body.to, event.body.cause, event.body.reason) });
      else if (event.type === "room.resumed" && previous?.kind === "notice" && previous.event.type === "room.paused" && sameAuthor(previous.event.from, event.from) && Date.parse(event.at) - Date.parse(previous.event.at) <= 300_000) previous.resumedAt = event.at;
      else deferred.push({ kind: "notice", key: `n${event.seq}`, event });
      continue;
    }
    if (event.type === "op.requested") {
      if (decided.has(event.body.id) && !retainedRequests.has(event.body.id)) { work.push(event); continue; }
      const row = { kind: "request" as const, key: `r${event.seq}`, at: event.at, request: { ...event.body, state: "pending" as const } };
      requests.set(event.body.id, row);
      deferred.push(row);
      continue;
    }
    if (event.type === "turn.ended") {
      // A final reply that no post of the session already carried is the session's answer here.
      const answers = (event.body.replies ?? []).filter(({ reply, posted }) =>
        reply.kind === "final" && !posted && sameHome(reply.home ?? { kind: "feed" }, home));
      const answer = !!event.body.final && answers.length > 0;
      const turn = turns.get(event.body.turn);
      turns.delete(event.body.turn);
      if (event.body.final && answer) {
        post(`a${event.seq}`, event.seq, { kind: "session", session: event.body.session }, event.at, event.body.final, event.body.attachments ?? [], answers.flatMap(({ reply }) => reply.target ? [reply.target] : []), undefined, undefined, undefined, event.body.data, event.body.dataAttachment);
      }
      // The answer to a DM shows unless a post already carried it there, or the same words just showed as the feed's answer.
      // A completed answer that no reply took anywhere shows as commentary too; a failed or stopped turn may have only part of one.
      const from: Principal = { kind: "session", session: event.body.session };
      const shown = answer && showsPost(from, answers.flatMap(({ reply }) => reply.target ? [reply.target] : []), depth);
      const dm = event.body.replies?.find(({ reply, posted }) => reply.kind === "final" && !posted && reply.home?.kind === "dm")?.reply.home?.session;
      if (home.kind === "feed" && depth?.commentary && event.body.final && !shown && (dm || event.body.outcome === "completed" && !answer && !event.body.replies?.some(({ posted }) => posted))) {
        post(`a${event.seq}`, event.seq, { kind: "session", session: event.body.session }, event.at, event.body.final, event.body.attachments ?? [], [], undefined, undefined, undefined, event.body.data, event.body.dataAttachment, undefined, [], { dm });
      }
      // A failed turn always gets its own row, even after its answer; it never folds into a work row. Its error is the
      // harness's raw text (r8), so the row shows only the owner words for its typed cause.
      if (event.body.outcome === "failed") {
        if (turn && turn.events.length > 1) work.push(...turn.events);
        const cause = event.body.cause;
        deferred.push({ kind: "failed", key: `f${event.seq}`, seq: event.seq, session: event.body.session, at: event.at, label: "Turn failed", cause: cause ? causes[cause] : "", ...(cause === "model_failed" && { wrap: true as const }) });
      }
      const posted = turn?.posted || !!answer;
      const duration = turn ? Date.parse(event.at) - Date.parse(turn.at) : NaN;
      // A turn whose start is outside the window keeps its row.
      if (event.body.outcome !== "failed" && (!posted || turn?.significant || event.body.outcome === "stopped" || !(duration < 60_000))) {
        if (turn) work.push(...turn.events);
        work.push(event);
      }
      continue;
    }
    work.push(event);
  }
  for (const last of waiting) comment(last);
  for (const sent of pending) post(`n${sent.id}`, 0, { kind: "owner" }, sent.at, sent.text, sent.attachments, sent.to, sent, undefined, undefined, sent.data, undefined, undefined, sent.rooms);
  flush();
  return rows;
}

// The local clock range elides a repeated day period, but keeps it when the range crosses noon.
export function timeSpan(start: string, end: string): string {
  const formatter = new Intl.DateTimeFormat([], { hour: "numeric", minute: "2-digit" });
  const a = formatter.formatToParts(new Date(start)), b = formatter.formatToParts(new Date(end));
  const last = b.map(part => part.value).join("").trim();
  if (a.map(part => part.value).join("").trim() === last) return last;
  const period = (parts: Intl.DateTimeFormatPart[]) => parts.find(part => part.type === "dayPeriod")?.value;
  const first = a.filter(part => period(a) && period(a) === period(b) ? part.type !== "dayPeriod" : true).map(part => part.value).join("").trim();
  return `${first} – ${last}`;
}

// Every event type has a plural group label, including types that do not currently appear in a work block.
export const eventGroups: Record<Event["type"], string> = {
 "discord.files_retrieved": "Retrieved Discord files",
 "discord.message": "Discord messages",
  "discord.member.joined": "Discord joins", "discord.member.left": "Discord leaves", "discord.channel.created": "Discord channels created", "discord.channel.updated": "Discord channels changed", "discord.channel.deleted": "Discord channels deleted", "discord.role.created": "Discord roles created", "discord.role.updated": "Discord roles changed", "discord.role.deleted": "Discord roles deleted",
  "connect.connector": "Connect connector changes", "account.failed": "account failures", "account.quota_low": "account quota alerts",
  "post.sent": "sent posts", "post.created": "posts", "session.started": "sessions started", "session.closed": "sessions closed", "session.compacted": "compactions",
  "session.restarted": "boxes replaced", "session.moved": "sessions moved", "session.cleared": "conversations cleared", "session.profile_changed": "profiles changed", "session.soul_changed": "SOUL.md changes", "session.renamed": "sessions renamed", "session.size_changed": "boxes shrunk", "session.account_changed": "account switches",
  "turn.started": "turns started", "turn.ended": "turns ended", "turn.activity": "turn updates", "transcript.changed": "transcript updates",
  "computer.changed": "computer changes", "box.changed": "box changes", "box.pressure": "memory warnings",
  "room.paused": "pauses", "room.resumed": "resumes", "room.limits_changed": "room limits changed", "room.deleting": "room deletions", "room.deleted": "room deletions",
  "op.requested": "requests", "op.decided": "requests decided", "op.ran": "requests run",
  "question.asked": "questions", "question.answered": "questions answered", "question.withdrawn": "questions withdrawn",
  "image.built": "images built", "image.failed": "image builds failed", "github.pr.opened": "pull requests opened", "github.pr.changed": "pull request updates",
  "github.pr.merged": "pull requests merged", "github.pr.closed": "pull requests closed", "github.ci.finished": "CI results", "git.main_updated": "default branch moves", "git.main_ci_finished": "default branch CI results", "github.issue.opened": "issues opened", "github.comment": "GitHub comments", "github.label": "GitHub labels", "github.mention": "GitHub mentions", "github.issue.changed": "issue updates", "github.issue.closed": "issues closed",
  "hook.fired": "manual subscription events", "hook.finished": "subscription runs", "hook.due": "subscription wakes", "hook.digest": "subscription digests", "tool.failed": "failed tool calls", "session.prompt_updated": "prompt updates", "notice.posted": "notices", "session.notice": "box notices",
  "shell.job.ended": "jobs finished", "shell.job.running": "job status", "grant.expired": "host grants expired",
  "host.switches_changed": "host switch changes", "host.disk_low": "disk warnings", "conversation.read": "read positions", "workflow.ended": "workflow runs", "workflow.changed": "workflow runs", "workflow.node": "workflow nodes", "workflow.item": "inbox items",
  "engine.restarted": "engine restarts",
  "service.changed": "service changes", "service.failed": "service failures", "service.message": "feed messages", "service.sent": "messages sent to feed",
  "council.changed": "council changes", "vote.asked": "votes asked", "vote.closed": "votes closed",
  "session.failed": "failure notices", "todo.changed": "list changes", "goal.set": "goals set", "goal.item_changed": "goal items changed", "goal.ended": "goals ended", "checkin.due": "check-ins",
};

// A full moment for a title, such as "Oct 31, 2026, 4:48 AM".
export const fullTime = (value: string): string => new Date(value).toLocaleString([], { dateStyle: "medium", timeStyle: "short" });

export const clock = (at: string): string => clockFormatter.format(new Date(at));

// The muted time on a row's name line: the clock today, else the date and the clock. Every row that scrolls in calls
// it, and toLocaleTimeString builds a new formatter on each call, so the two formatters are made once.
const clockFormatter = new Intl.DateTimeFormat([], { hour: "numeric", minute: "2-digit" });
const date = new Intl.DateTimeFormat([], { month: "short", day: "numeric" });
export function formatTime(value: string): string {
  const at = new Date(value);
  return at.toDateString() === new Date().toDateString() ? clockFormatter.format(at) : `${date.format(at)}, ${clockFormatter.format(at)}`;
}

// How long ago in a list row: "now", "5 min", "3 h", "Yesterday", else the date.
export function shortAgo(value: string, now: number): string {
  const at = new Date(value), minutes = Math.floor((now - at.getTime()) / 60_000), day = new Date(now);
  if (minutes < 1) return "now";
  if (minutes < 60) return `${minutes} min`;
  if (at.toDateString() === day.toDateString() || minutes < 6 * 60) return `${Math.floor(minutes / 60)} h`;
  day.setDate(day.getDate() - 1);
  return at.toDateString() === day.toDateString() ? "Yesterday" : date.format(at);
}

// A post the owner forwards, as the composer holds it until a send or a remove.
export type Quote = { author: string; at: string; text: string; data?: JSONData; attachments: Attachment[] };

// As in v1, a forward quotes the post above the owner's words. It travels as a markdown blockquote, so the feed
// draws it as a quote and the session that reads the post sees the quoted text. The empty quoted line keeps the
// label its own paragraph, so a quoted list or table still renders. Every line break, a lone CR too, starts a quoted line.
export function quoted({ author, at, text }: Quote, note: string): string {
  const lines = [`**Forwarded from ${author}** · ${formatTime(at)}`, "", ...text.split(/\r\n|\r|\n/)];
  return lines.map(line => line ? `> ${line}` : ">").join("\n") + (note.trim() ? `\n\n${note.trim()}` : "");
}

// A day row's label: "Today", "Yesterday", else the weekday and date, with the year only when it is not this year.
export function dayLabel(value: string, now: number): string {
  const at = new Date(value), day = new Date(now);
  if (at.toDateString() === day.toDateString()) return "Today";
  day.setDate(day.getDate() - 1);
  if (at.toDateString() === day.toDateString()) return "Yesterday";
  return at.toLocaleDateString([], { weekday: "long", month: "long", day: "numeric", ...at.getFullYear() !== day.getFullYear() && { year: "numeric" } });
}

// A muted time from now, such as "in 59 minutes" or "2 minutes ago".
const relative = new Intl.RelativeTimeFormat([], { numeric: "auto" });
export function fromNow(value: string, now: number): string {
  const minutes = Math.round((new Date(value).getTime() - now) / 60_000);
  if (minutes === 0) return new Date(value).getTime() > now ? "in under a minute" : "just now";
  if (Math.abs(minutes) < 60) return relative.format(minutes, "minute");
  const hours = Math.round(minutes / 60);
  return Math.abs(hours) < 24 ? relative.format(hours, "hour") : relative.format(Math.round(hours / 24), "day");
}

// A command line the owner can read back exactly: an argument with anything but plain
// characters, or an empty one, is single-quoted as a POSIX shell would read it.
export function commandLine(argv: string[]): string {
  return argv.map(arg => /^[\w@%+=:,./-]+$/.test(arg) ? arg : `'${arg.replaceAll("'", `'\\''`)}'`).join(" ");
}

// A request's first line, split around the host or repository it names, so that name shows in mono. named is empty when
// the line does not name it.
export function requestLine(card: Pick<Card, "body" | "target">): { text: string; named: string; after: string } {
  const text = card.body?.split("\n")[0] ?? "", name = card.target.kind === "room" ? "" : card.target.name;
  const at = name ? text.indexOf(name) : -1;
  return at < 0 ? { text, named: "", after: "" } : { text: text.slice(0, at), named: name, after: text.slice(at + name.length) };
}

// A sentence that continues after a middle dot loses its period.
export const clause = (text: string) => text.replace(/\.$/, "");

// Files the browser shows inline as a thumbnail; other types get a file card.
export const isImage = (file: Attachment) => /^image\/(png|jpeg|gif|webp)$/.test(file.media);
// An image shows as a thumbnail until it fails to load, such as on a device without the files scope; then it becomes a file card.
export const isThumb = (file: Attachment, failed: readonly string[]) => isImage(file) && !failed.includes(file.sha256);

// A file size as v1 shows it, such as "512 B", "12.4 KB" or "3.1 MB".
export function fileSize(bytes: number): string {
  return bytes < 1024 ? `${bytes} B` : bytes < 1024 * 1024 ? `${(bytes / 1024).toFixed(1)} KB`
    : bytes < 1024 ** 3 ? `${(bytes / 1024 / 1024).toFixed(1)} MB` : `${(bytes / 1024 ** 3).toFixed(1)} GB`;
}

// A long path in an activity label keeps its first folder and its last two parts, so the file name always shows:
// "editing next/engine/approve/store/files.go" becomes "editing next/…/store/files.go".
export const shortPaths = (label: string) => label.replace(/\S+(?:\/\S+){4,}/g, path => {
  const parts = path.split("/");
  return [parts[0], "…", ...parts.slice(-2)].join("/");
});

export const count = (n: number, word: string) => `${n} ${word}${n === 1 ? "" : "s"}`;

// A session the room no longer lists.
export const closedSession = "A closed session";

// How the room store and a PR's row match a tracked PR.
export const prKey = (repo: string, number: number): string => `${repo}#${number}`;

// A tracked PR's live state in the words a row shows. A tone marks only what needs someone, as color marks attention (spec 5.13).
export function prWords(pr: PrSummary): { label: string; tone?: "failed" | "warning" }[] {
  if (pr.state === "merged") return [{ label: "Merged" }];
  if (pr.state === "closed") return [{ label: "Closed" }];
  const words: { label: string; tone?: "failed" | "warning" }[] = [];
  if (pr.ci === "cancelled") words.push({ label: pr.cancelledChecks?.length ? `CI cancelled: ${pr.cancelledChecks.join(", ")}` : "CI cancelled", tone: "warning" });
  else if (pr.ci === "failure") words.push({ label: "CI failed", tone: "failed" });
  else if (pr.ci === "pending") words.push({ label: "CI running" });
  else if (pr.ci === "success") words.push({ label: "CI passed" });
  if (pr.review === "changes_requested") words.push({ label: "Changes requested", tone: "warning" });
  else if (pr.review === "approved") words.push({ label: "Approved" });
  if (pr.merge === "conflict") words.push({ label: "Conflict", tone: "failed" });
  return words;
}

// A part of a work row's or a lane's collapsed line; trouble carries the warning tone.
export type SummaryPart = { text: string; tone?: "warning" };

// How long work took, in whole minutes as T3 Code's "Worked for 20s".
const took = (first: number, last: number) => {
  const minutes = Math.round((last - first) / 60_000);
  return minutes < 1 ? "under a minute" : minutes < 60 ? `${minutes} min` : `${Math.floor(minutes / 60)} h${minutes % 60 ? ` ${minutes % 60} min` : ""}`;
};

// Trouble comes in this order, before anything else.
const trouble: Notice["kind"][] = ["tool", "job", "stopped", "compaction"];

// The parts notices count, ranked: anything in warning tone first, then in the catalog's order. Notices with the same
// plural count together, each thing they name once; one thing alone says its own words.
function tally(notices: Notice[]): (SummaryPart & { rank: number })[] {
  const groups = new Map<string, { one: string; many: string; tone: Notice["tone"]; kind: Notice["kind"]; keys: Set<string>; unnamed: number }>();
  for (const { count, tone, kind } of notices) {
    if (!count) continue;
    const [one, many, amount = 1, keys = []] = count;
    const group = groups.get(many) ?? groups.set(many, { one, many, tone, kind, keys: new Set(), unnamed: 0 }).get(many)!;
    if (keys.length) for (const key of keys) group.keys.add(key);
    else group.unnamed += amount;
  }
  return [...groups.values()].map(({ one, many, tone, kind, keys, unnamed }) => ({
    text: keys.size + unnamed === 1 ? one : `${keys.size + unnamed} ${many}`, ...tone === "warning" && { tone }, rank: tone === "warning" ? trouble.indexOf(kind) - trouble.length : summaryOrder.indexOf(kind),
  })).sort((a, b) => a.rank - b.rank);
}

// Words about a session said inside its own lane, which already names it: "boxes-lead compacted 308k → 71k" reads
// "compacted 308k → 71k", "boxes-lead's job failed" reads "job failed", "boxes-lead is now on opus" reads "now on opus",
// and "2 compactions by boxes-lead" reads "2 compactions".
export function ownWords(text: string, who: string): string {
  if (text.startsWith(`${who}'s `)) return text.slice(who.length + 3);
  if (text.startsWith(`${who} is `)) return text.slice(who.length + 4);
  if (text.startsWith(`${who} `)) return text.slice(who.length + 1);
  for (const tail of [` by ${who}`, ` for ${who}`]) if (text.endsWith(tail)) return text.slice(0, -tail.length);
  return text;
}

// Notices with one fold key say their news once: in its own words for one session, in its folded words for several.
export function foldNotices(notices: Notice[]): Notice[] {
  const sessions = new Map<string, Set<string | undefined>>();
  const kept = notices.filter(notice => {
    if (!notice.foldKey) return true;
    const seen = sessions.get(notice.foldKey);
    sessions.set(notice.foldKey, (seen ?? new Set()).add(notice.session));
    return !seen;
  });
  return kept.map(notice => {
    const n = notice.foldKey ? sessions.get(notice.foldKey)?.size ?? 1 : 1;
    return n > 1 && notice.count && notice.folded ? { ...notice, count: [notice.folded(n), notice.count[1]] } : notice;
  });
}

// A collapsed work row's line in at most three parts, problems first: tool errors, failed jobs and stopped turns in
// warning tone, then how the agents were steered (compaction, model changes, box restarts, jobs left running), then who
// worked and for how long, such as "lead-web worked for 6 min", which always shows, then other activity. When nothing stands out it reads
// "lead-web worked for 6 min · 1 job". The time runs from the first turn's start to the last turn's end in the row;
// without both ends the line says "lead-web worked". A DM's saved steps give the start that a reloaded window lacks.
export function workParts(events: Event[], name: Name, until?: string, from?: string): SummaryPart[] {
  const notices = foldNotices(events.flatMap(event => notice(event, { name }) ?? []));
  // One event that is not a turn's says its own line; a job, a computer and a prompt update open to more.
  const [only] = notices;
  if (notices.length === 1 && !until && only.kind !== "turn" && only.kind !== "stopped" && only.kind !== "background" && only.kind !== "job" && only.kind !== "computer" && only.kind !== "prompt") return [{ text: only.line || "Activity", ...only.tone === "warning" && { tone: only.tone } }];
  const turns = new Set<string>();
  let first = Infinity, last = -Infinity;
  for (const event of events) {
    if (event.type === "turn.started") { turns.add(event.body.session); first = Math.min(first, Date.parse(event.at)); }
    if (event.type === "turn.ended") { turns.add(event.body.session); last = Math.max(last, Date.parse(event.at)); }
  }
  if (until) last = Math.max(last, Date.parse(until));
  if (from) first = Math.min(first, Date.parse(from));
  const sessions = [...turns];
  const named = sessions.slice(0, 3).map(name);
  const names = named.length < 2 ? named[0] : named.length === 2 ? named.join(" and ") : `${named.slice(0, -1).join(", ")} and ${named.at(-1)}`;
  const workers = sessions.length > 3 ? `${named.join(", ")} and ${sessions.length - 3} more` : names;
  const worked = sessions.length ? [{ text: `${workers} worked${sessions.length === 1 && last >= first ? ` for ${took(first, last)}` : ""}`, rank: summaryOrder.indexOf("feed") - 0.5 }] : [];
  // Who worked always shows, so the line names the sessions its trouble is about.
  const parts = [...tally(notices).slice(0, 3 - worked.length), ...worked].sort((a, b) => a.rank - b.rank).map(({ rank: _, ...part }) => part);
  return parts.length ? parts : [{ text: notices.map(notice => notice.line).find(Boolean) || "Activity" }];
}
export const workSummary = (events: Event[], name: Name, until?: string, from?: string): string => workParts(events, name, until, from).map(part => part.text).join(" · ");

// A lane's header in an opened work row: what woke the session, for how long it worked, and what its notices count,
// such as "boxes-lead woke on root's post · 4 min · 1 turn stopped". own is the events the row's notices say are about
// the session. A session with no turn in the row, such as one that compacted after its turn ended, is named by its
// notices alone: "boxes-lead · compacted 147k → 56k".
export function laneParts(session: string, own: Event[], inputs: Event[], name: Name): SummaryPart[] {
  const starts = own.flatMap(event => event.type === "turn.started" ? [event] : []);
  const ends = own.flatMap(event => event.type === "turn.ended" ? [event] : []);
  const woke = (starts[0]?.body.inputs ?? []).flatMap(id => inputs.find(input => input.id === id) ?? []);
  const header = `${name(session)}${woke.length ? ` woke on ${wake(woke, { name })}` : starts.length ? " woke" : ends.length ? " worked" : ""}`;
  const turns = Math.max(starts.length, ends.length);
  return [
    { text: header },
    ...turns > 1 ? [{ text: `${turns} turns` }] : [],
    ...starts.length && ends.length ? [{ text: took(Date.parse(starts[0].at), Date.parse(ends[ends.length - 1].at)) }] : [],
    ...tally(own.flatMap(event => notice(event, { name }) ?? [])).slice(0, 3).map(({ rank: _, text, ...part }) => ({ ...part, text: ownWords(text, name(session)) })),
  ];
}

// Whether a work row has nothing to open: one event, which its summary already says. A request opens to its details, a
// PR to its link and a prompt update to its diff.
export function workIsBare(events: Event[], name: Name, until?: string): boolean {
  const [only] = events;
  return events.length === 1 && only.type !== "op.requested" && only.type !== "github.pr.opened" && only.type !== "github.pr.changed" && only.type !== "session.prompt_updated" && workSummary(events, name, until) === notice(only, { name })?.line;
}

// A request that never expires, such as host access, has no expiry; it waits for a decision.
export const expiryTime = (expires: string | undefined): number => expires ? Date.parse(expires) : Infinity;
export const byExpiry = (a: { expires?: string }, b: { expires?: string }): number => Math.sign(expiryTime(a.expires) - expiryTime(b.expires)) || 0;
export const expiryText = (expires: string | undefined, now: number): string => expires ? "Expires " + fromNow(expires, now) : "Waits for a decision";

// The owning post boundary identifies its data file by attachment position, not a guessed filename.
// Keep original positions so a remaining file still opens the correct item in the media viewer.
export function visibleAttachments(attachments: Attachment[], associated?: number | null) {
  return attachments.map((file, position) => ({ file, position })).filter(({ position }) => position !== associated);
}

import type { Event, FailureCause, PrChange, PrChanged, PrChangeKind, SessionCloseReason } from "./contract.gen.ts";
import { engineRestartText } from "./engine-restarted.ts";
import { endCause, failed } from "./jobs.ts";

// The one place that words events for the owner, so the room feed and a session's page say the same thing. It mirrors
// room/delivery_render.go, which words them for agents. Sessions are named at render time, so a rename shows everywhere.

// What a notice is about, in owner terms. An opened work row picks its icon by kind.
export type NoticeKind =
  | "turn" | "stopped" | "job" | "tool" | "compaction" | "profile" | "restart" | "box" | "computer" | "memory"
  | "started" | "closed" | "session" | "request" | "decision" | "pr" | "pr-update" | "image" | "feed" | "sent"
  | "post" | "discord" | "subscription" | "room" | "notice" | "goal" | "checkin" | "question" | "workflow" | "account";

export type Notice = {
  // The session the notice is about; room-wide notices have none.
  session?: string;
  kind: NoticeKind;
  line: string;
  // A tone marks only what needs someone, as color marks attention (spec 5.13).
  tone?: "warning" | "failed";
  // Whether the room feed shows it, in a work row or a row of its own. The session page shows every notice it reads.
  feed: boolean;
  // A notice that stands in a row of its own in the feed and never folds into work.
  row?: true;
  // Raw detail behind the line, such as a tool's error, for an opened row.
  detail?: string;
  // What a collapsed work row counts it as, singular and plural, such as ["job", "jobs"]. Uncounted notices have none.
  count?: [string, string];
  // Notices with one fold key are the same news, so a run shows them once.
  foldKey?: string;
};

// The order a collapsed work row gives its counts in.
export const countOrder: NoticeKind[] = ["feed", "sent", "stopped", "job", "image", "pr", "pr-update", "decision", "started", "closed", "memory"];

export type NoticeContext = { name: (session: string) => string };

// The session an event is about; events without one belong to the room feed only.
export function subject(event: Event): string | undefined {
  switch (event.type) {
    case "discord.files_retrieved": case "discord.message": case "discord.member.joined": case "discord.member.left": case "discord.channel.created": case "discord.channel.updated": case "discord.channel.deleted": case "discord.role.created": case "discord.role.updated": case "discord.role.deleted": case "host.switches_changed": case "engine.restarted": return undefined;
    case "post.sent": case "git.main_updated": case "git.main_ci_finished": case "transcript.changed": case "connect.connector": case "account.failed": case "account.quota_low": case "room.paused": case "room.resumed": case "room.limits_changed": case "room.deleting": case "room.deleted": case "host.disk_low": case "conversation.read": case "post.created": case "image.built": case "image.failed": case "box.pressure": case "grant.expired": case "session.profile_changed": case "session.failed": case "goal.set": case "goal.item_changed": case "goal.ended": case "checkin.due": return undefined;
    case "service.changed": case "service.failed": case "service.message": case "hook.fired": case "hook.finished": case "hook.due": case "hook.digest": case "notice.posted": return undefined;
    case "service.sent": return event.from.session;
    case "op.requested": return event.body.by.session;
    case "op.decided": case "op.ran": return event.from.session;
    default: return event.body.session;
  }
}

export const causes: Record<FailureCause, string> = {
  create_failed: "Its workspace could not be created on the host",
  start_failed: "Its workspace could not start on the host",
  no_hello: "Its workspace did not connect in time",
  engine_restarted: "Dyna restarted while it set up the workspace",
  remove_failed: "Dyna could not remove its workspace",
  archive_failed: "Dyna could not save the session's branch",
  grant_inactive: "The host execution grant is no longer active",
  host_lost: "The host stopped answering during the run",
  run_timeout: "It reached its time limit",
  host_busy: "host busy, try again later",
  nested_device_missing: "The host lacks the TUN device needed for nested containers",
  kvm_device_missing: "The host lacks the KVM device",
  github_failed: "GitHub refused the request or did not answer",
  stale: "Something it depended on changed before it ran",
  interrupted: "Dyna stopped during the run, so the outcome is unknown",
  internal: "Dyna had an internal error",
  setup_failed: "Its workspace could not set up the repository",
  model_failed: "The model provider refused or failed the request",
  output_limit: "The reply reached the model's output limit",
  bad_result: "A schema step's worker ended without a final text that matches the schema",
  harness_failed: "The agent program stopped unexpectedly",
  set_model_failed: "The session could not switch to its new model",
  not_started: "It stopped before it began",
  closed: "Its session was closing",
  workflow_failed: "Its workflow script failed",
};

// Why the engine closed a session, after "closed". The engine closes a session whose box stayed stopped for 7 days.
const closeReasons: Record<SessionCloseReason, string> = { dormant: "after 7 quiet days", disk: "to free disk" };

const changeWords: Record<PrChangeKind, string> = {
  ci_failed: "CI failed", ci_cancelled: "CI cancelled", ci_passed: "CI passed", changes_requested: "changes requested", approved: "approved",
  conflict: "conflicts with its base", merged: "merged", closed: "closed without merging", comment: "new comments", metadata: "details changed", pushed: "pushed",
  opened: "opened", ready: "ready for review", draft: "converted to draft",
};

// The changes of a github.pr.changed event that say something; the rest only keep state current.
export const wakingChanges = (body: PrChanged): PrChange[] => (body.changes ?? []).filter(change => change.kinds?.length);
export const changeLine = ({ pr, kinds }: PrChange): string => `${pr.repo}#${pr.number} ${(kinds ?? []).map(kind => changeWords[kind]).join(", ")}`;

// How long an image build took, such as "under a second", "12 s" or "3 min".
const buildTime = (seconds: number) => seconds < 1 ? "under a second" : seconds < 60 ? `${Math.round(seconds)} s` : `${Math.round(seconds / 60)} min`;

// A cause in the middle of a sentence.
const lower = (text: string) => text[0].toLowerCase() + text.slice(1);
const preview = (text: string) => {
  const line = text.replace(/\s+/g, " ").trim();
  return line.length > 140 ? `${line.slice(0, 139)}…` : line;
};

// One event in the owner's words. Events with nothing to say anywhere, such as read positions and Discord server
// changes that only subscribers hear of, have no notice.
export function notice(event: Event, { name }: NoticeContext): Notice | undefined {
  const session = subject(event);
  const say = (kind: NoticeKind, line: string, more: Partial<Notice> = {}): Notice => ({ ...session && { session }, kind, line, feed: true, ...more });
  // Owner-only alerts show in Needs you and on their own pages, never in a room feed.
  const quiet = { feed: false };
  switch (event.type) {
    case "discord.files_retrieved": return say("discord", `Files from Discord message ${event.body.message} in #${event.body.channelName}, sent by ${event.body.author}`);
    case "discord.message": return say("discord", `Discord · ${event.body.author} · #${event.body.channelName}: ${event.body.text}`);
    case "post.sent": case "post.created": return say("post", event.body.text);
    case "engine.restarted": return say("room", engineRestartText(event.body), { row: true });
    // Only a replaced box loses work, so only it shows in the feed, in a row of its own.
    case "session.restarted": {
      const who = name(event.body.session);
      if (event.body.imageUpdated) return say("restart", `${who}'s box restarted on a new image`, quiet);
      if (event.body.stopped || event.body.refreshed) return say("restart", `${who}'s box restarted`, quiet);
      return say("restart", `${who}'s box was replaced. Unpushed work in the old volume is gone.`, { tone: "warning", row: true });
    }
    case "session.started": return say("started", `${name(event.body.session)} started`, { count: ["session started", "sessions started"] });
    // A close the engine made for its own reason says why, and is no news in the count.
    case "session.closed": return event.body.reason
      ? say("closed", `${name(event.body.session)} closed ${closeReasons[event.body.reason]}`)
      : say("closed", `${name(event.body.session)} closed`, { count: ["closed", "closed"] });
    case "session.compacted": return event.body.error
      ? say("compaction", `${name(event.body.session)} could not compact its conversation`, { tone: "warning", detail: event.body.error })
      : say("compaction", `${name(event.body.session)} compacted its conversation`);
    case "session.moved": return say("session", `${name(event.body.session)} moved under ${name(event.body.newParent)}`);
    case "session.cleared": return say("session", `Cleared ${name(event.body.session)}'s conversation`, { row: true });
    case "session.profile_changed": return say("profile", `${name(event.body.session)} is now on ${event.body.profile}`, quiet);
    case "session.failed": return say("session", `${event.body.failures?.map(failure => failure.name).join(", ") || "A session"} failed`, { ...quiet, tone: "failed" });
    case "computer.changed": return say("computer", `${name(event.body.session)} ${event.body.to === "running" ? "opened" : "closed"} its computer`);
    // Box lifecycle stays out of the feed; only a failed or lost box, or a close that failed to remove its box, shows,
    // as a failed row with its cause. A lost box that then fails has said why already.
    case "box.changed": {
      const { to, cause, from } = event.body, who = name(event.body.session);
      if ((to === "failed" || to === "lost" || cause) && !(to === "failed" && from === "lost")) return say("box", `${who}'s box ${to === "lost" ? "stopped unexpectedly" : "failed"}${cause ? `: ${lower(causes[cause])}` : ""}`, { tone: "failed", row: true });
      return say("box", `${who}'s box is ${to}`, quiet);
    }
    case "turn.started": return say("turn", `${name(event.body.session)} started a turn`);
    case "turn.activity": return say("turn", event.body.label);
    case "turn.ended": {
      const { outcome, final, cause, error } = event.body, who = name(event.body.session);
      if (outcome === "failed") return say("turn", `${who}'s turn failed: ${cause ? lower(causes[cause]) : error || "no reason was given"}`, { tone: "failed" });
      if (outcome === "stopped") return say("stopped", `${who}'s turn stopped${final ? "" : " with no reply"}`, { tone: "warning", count: ["turn stopped", "turns stopped"] });
      return say("turn", `${who} finished${final ? "" : " with no reply"}`);
    }
    case "tool.failed": return say("tool", `${name(event.body.session)}'s ${event.body.tool} call failed`, { ...quiet, tone: "warning", detail: event.body.error });
    case "shell.job.ended": {
      const who = name(event.body.session), job = event.body.description ? `job "${event.body.description}"` : "job";
      const counted = { count: ["job", "jobs"] as [string, string] };
      if (event.body.end.kind === "stopped") return say("job", `${who} stopped its ${job}`, counted);
      return failed(event.body) ? say("job", `${who}'s ${job} failed: ${endCause(event.body, who)}`, { ...counted, tone: "warning" }) : say("job", `${who}'s ${job} finished`, counted);
    }
    // A running job's check-in is for the session that owns the job.
    case "shell.job.running": return say("job", `${name(event.body.session)}'s ${event.body.description ? `job "${event.body.description}"` : "job"} is still running after ${event.body.ranMinutes} min`, quiet);
    case "op.requested": {
      const by = event.body.by;
      return say("request", `${by.kind === "owner" ? "You" : by.session ? name(by.session) : "Dyna"} ${by.kind === "owner" ? event.body.card.title.replace(/^asks\b/, "ask") : event.body.card.title}${event.body.card.target.name ? ` · ${event.body.card.target.name}` : ""}`);
    }
    case "op.decided": {
      const { by, approved } = event.body.decision, who = by.session ? name(by.session) : "you";
      return say("decision", `${by.session ? who : "You"} ${approved ? "approved" : "denied"} a request`, approved ? { count: [`approval by ${who}`, `approvals by ${who}`] } : {});
    }
    case "op.ran": return event.body.state === "failed"
      ? say("request", `A request failed${event.body.result.cause ? `: ${lower(causes[event.body.result.cause])}` : `, exit code ${event.body.result.exitCode}`}`, { tone: "failed" })
      : say("request", "A request ran");
    case "question.asked": return say("question", `${name(event.body.session)} asked you a question`, quiet);
    case "question.answered": return say("question", "You answered a question", quiet);
    case "question.withdrawn": return say("question", `${name(event.body.session)} withdrew a question`, quiet);
    case "image.built": return say("image", `Image for ${event.body.repo} built in ${buildTime(event.body.seconds)}`, { count: ["image built", "images built"] });
    // The reason is raw build output (r8); the build log holds it.
    case "image.failed": return say("image", `Image for ${event.body.repo} failed`, { tone: "failed" });
    // A pull request opened on GitHub that no session tracks is for subscribers.
    case "github.pr.opened": {
      const pr = `pull request ${event.body.repo}#${event.body.number}`;
      return event.body.session ? say("pr", `${name(event.body.session)} opened ${pr}`, { count: ["pull request opened", "pull requests opened"] }) : say("pr", `Someone opened ${pr}`, quiet);
    }
    // A PR that moved without news, such as CI starting, only updates its state on the rows that show it.
    case "github.pr.changed": {
      const changes = wakingChanges(event.body);
      return say("pr-update", changes.map(changeLine).join(" · "), { feed: changes.length > 0, count: ["pull request update", "pull request updates"] });
    }
    // The typed PR events, issue events and default branch events exist for subscribers and sessions; a PR's rows come
    // from github.pr.changed.
    case "github.pr.merged": case "github.pr.closed": case "github.ci.finished": case "git.main_updated": case "git.main_ci_finished": case "github.issue.opened": case "github.comment": case "github.label": case "github.mention": case "github.issue.changed": case "github.issue.closed": return undefined;
    case "service.message": {
      const text = preview(event.body.text);
      return say("feed", `${event.body.service} · ${event.body.author}${text ? `: ${text}` : " (data)"}`, { count: ["feed message", "feed messages"] });
    }
    case "service.sent": {
      const who = event.from.kind === "owner" ? "You" : event.from.session ? name(event.from.session) : event.body.service, text = preview(event.body.text);
      return say("sent", `${who} → ${event.body.to} · ${event.body.service}${text ? `: ${text}` : ""}`, { count: ["sent to feed", "sent to feed"] });
    }
    case "service.changed": case "service.failed": return undefined;
    // Subscribers hear of server events; no row shows them.
    case "discord.member.joined": case "discord.member.left": case "discord.channel.created": case "discord.channel.updated": case "discord.channel.deleted": case "discord.role.created": case "discord.role.updated": case "discord.role.deleted": return undefined;
    case "grant.expired": return say("request", "A host execution grant expired");
    // The owner reads this feed; a room's root may also pause it.
    case "room.paused": case "room.resumed": return say("room", `${event.from.session ? name(event.from.session) : "You"} ${event.type === "room.paused" ? "paused" : "resumed"} the room`, { row: true });
    case "host.switches_changed": {
      const { host, agents, ci } = event.body;
      const switches = [agents === undefined ? "" : `agents ${agents ? "on" : "off"}`, ci === undefined ? "" : `ci ${ci ? "on" : "off"}`].filter(Boolean);
      return say("room", `You set host ${host}: ${switches.join(", ")}`, { row: true });
    }
    case "room.deleting": return say("room", "You deleted the room", { row: true });
    case "room.deleted": return undefined;
    // Only the owner sets room limits. Zero means no limit. GB and MB count 2^30 and 2^20 bytes, as the Home meters do;
    // a limit under 1 GB shows in MB, rounded up to at least 1, so a real limit never reads as zero.
    case "room.limits_changed": {
      const { cpus, memBytes } = event.body, gb = memBytes / 2 ** 30;
      if (!cpus && !memBytes) return say("room", "You removed the room limit", { row: true });
      const cpu = cpus ? `${cpus} CPU${cpus === 1 ? "" : "s"}` : "no CPU limit";
      const mem = !memBytes ? "no memory limit" : gb < 1 ? `${Math.max(1, Math.round(memBytes / 2 ** 20))} MB` : `${Number.isInteger(gb) ? gb : gb.toFixed(1)} GB`;
      return say("room", `You set the room limit to ${cpu} and ${mem}`, { row: true });
    }
    // A crew's closed session leaves the sessions panel, so its run leaves a row in the room.
    case "workflow.ended": return say("workflow", `Workflow ${event.body.name} ${event.body.state}`, { row: true });
    case "workflow.pause_changed": case "workflow.step_changed": case "workflow.status_changed": return undefined;
    // Goals show in About and the session list.
    case "goal.set": return say("goal", `New goal: ${event.body.text}`, quiet);
    case "goal.item_changed": return say("goal", `Goal item ${event.body.state}: ${event.body.text}`, quiet);
    case "goal.ended": return say("goal", `Goal ${event.body.state}: ${event.body.summary}`, quiet);
    case "checkin.due": {
      const stalled = event.body.children?.length ?? 0;
      return say("checkin", `Check-in on ${stalled} stalled ${stalled === 1 ? "session" : "sessions"}`, quiet);
    }
    case "box.pressure": return say("memory", event.body.kind === "max" ? "A session reached its memory limit" : "A session is short of memory", { count: ["memory warning", "memory warnings"] });
    // A schedule that does its job quietly says nothing in the feed. A failure and any post of its own still show.
    // Subscriptions have no names, only IDs, so their lines say "a subscription".
    case "hook.finished": {
      const { result, exitCode, cause } = event.body;
      return say("subscription", `A subscription's run ${result}${cause ? `: ${lower(causes[cause])}` : `, exit code ${exitCode}`}`, result === "failed" ? { tone: "failed" } : quiet);
    }
    case "hook.due": return say("subscription", "A subscription is due", quiet);
    case "hook.fired": return say("subscription", "A subscription received custom data", quiet);
    case "hook.digest": {
      const count = (event.body.events?.length ?? 0) + (event.body.more ?? 0);
      return say("subscription", `Digest of ${count} ${count === 1 ? "event" : "events"} from a subscription`, { row: true });
    }
    case "notice.posted": case "session.notice": return say("notice", event.body.text);
    case "account.failed": return say("account", `${event.body.name || "An account"} needs a new sign-in`, quiet);
    case "host.disk_low": return say("room", `Host ${event.body.host} is low on disk`, quiet);
    // Live only: the room store keeps them out of every feed window.
    case "account.quota_low": case "transcript.changed": case "connect.connector": case "conversation.read": return undefined;
  }
}

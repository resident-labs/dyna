import type { Event, FailureCause, PrChange, PrChanged, PrChangeKind, PromptSectionChange, SessionCloseReason, VoteReply } from "./contract.gen.ts";
import { engineRestartText } from "./engine-restarted.ts";
import { endCause, failed } from "./jobs.ts";

// The one place that words events for the owner, so the room feed and a session's page say the same thing. It mirrors
// room/delivery_render.go, which words them for agents. Sessions are named at render time, so a rename shows everywhere.

// What a notice is about, in owner terms. An opened work row picks its icon by kind.
export type NoticeKind =
  | "turn" | "stopped" | "background" | "job" | "tool" | "compaction" | "profile" | "restart" | "box" | "computer" | "memory"
  | "started" | "closed" | "session" | "request" | "decision" | "pr" | "pr-update" | "image" | "feed" | "sent"
  | "post" | "discord" | "subscription" | "room" | "notice" | "goal" | "checkin" | "question" | "workflow" | "account" | "prompt";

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
  // Raw detail behind the line, such as a tool's error, for a tooltip in an opened row.
  detail?: string;
  // The page the line names, such as an opened pull request.
  url?: string;
  // What a collapsed work row says for it: the words when it counts one thing, and the plural that follows a number
  // when it counts more, such as ["1 job", "jobs"]. amount counts more than one, as jobs a turn left running, and keys
  // name what it counts when the same thing can be counted twice, as a job each turn lists again while it runs.
  // Notices with the same plural are counted together; uncounted notices have none.
  count?: [one: string, many: string, amount?: number, keys?: string[]];
  // Notices with one fold key are the same news for several sessions, such as one AGENTS.md edit reaching each of them, so
  // a run says it once, in the words folded gives for that many sessions.
  foldKey?: string;
  folded?: (sessions: number) => string;
};

const voteWords = { yes: "yes", fix: "yes, but fix this", no: "no" };
// One member's answer to a vote, as "Maeve: yes, but fix this. The error state shows nothing."
export const voteAnswer = ({ name, answer, reason }: VoteReply): string => `${name}: ${answer ? voteWords[answer] : "no answer in time"}${reason ? `. ${reason}` : ""}`;

// The order a collapsed work row tells its parts in, after anything in warning tone: how the agents are being steered,
// then activity. The row's "worked" part goes before activity.
export const summaryOrder: NoticeKind[] = ["tool", "stopped", "compaction", "prompt", "profile", "account", "restart", "feed", "sent", "job", "background", "image", "pr", "pr-update", "decision", "started", "closed", "memory"];

// The kinds of notice that tell what one session went through, so the session gets a lane of its own in a work row.
export const laneKinds = new Set<NoticeKind>(["turn", "stopped", "background", "job", "tool", "compaction", "profile", "account", "restart", "computer"]);

export type NoticeContext = { name: (session: string) => string };

// The session an event is about; events without one belong to the room feed only.
export function subject(event: Event): string | undefined {
  switch (event.type) {
    case "discord.files_retrieved": case "discord.message": case "discord.member.joined": case "discord.member.left": case "discord.channel.created": case "discord.channel.updated": case "discord.channel.deleted": case "discord.role.created": case "discord.role.updated": case "discord.role.deleted": case "host.switches_changed": case "engine.restarted": return undefined;
    case "post.sent": case "git.main_updated": case "git.main_ci_finished": case "todo.changed": case "transcript.changed": case "connect.connector": case "account.failed": case "account.quota_low": case "room.paused": case "room.resumed": case "room.limits_changed": case "room.deleting": case "room.deleted": case "host.disk_low": case "conversation.read": case "post.created": case "image.built": case "image.failed": case "box.pressure": case "grant.expired": case "session.profile_changed": case "session.failed": case "goal.set": case "goal.item_changed": case "goal.ended": case "checkin.due": return undefined;
    case "service.changed": case "service.failed": case "service.message": case "hook.fired": case "hook.finished": case "hook.due": case "hook.digest": case "notice.posted": return undefined;
    case "council.changed": case "vote.asked": case "vote.closed": return undefined;
    case "workflow.changed": case "workflow.node": case "workflow.item": return undefined;
    case "service.sent": return event.from.session;
    case "op.requested": return event.body.by.session;
    case "op.decided": case "op.ran": return event.from.session;
    default: return event.body.session;
  }
}

// The provider's raw error is detail for logs; the owner hears what to do about it.
const modelFailureMessage = "The provider could not complete that task. Switch to another model or another provider.";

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
  model_failed: modelFailureMessage,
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

// A token count as the owner reads it, such as "308k".
const thousands = (tokens: number) => `${Math.round(tokens / 1000)}k`;
// An arrow between two values that never wraps away from them.
const arrow = "\u00a0→\u00a0";
// A cause in the middle of a sentence.
const lower = (text: string) => text[0].toLowerCase() + text.slice(1);
const preview = (text: string) => {
  const line = text.replace(/\s+/g, " ").trim();
  return line.length > 140 ? `${line.slice(0, 139)}…` : line;
};

// The prompt sections a session reads, in the owner's words; a section with no name here shows its key.
const sectionNames: Record<string, string> = {
  project_context: "AGENTS.md", dyna_goal: "Goal", dyna_todos: "Todos", dyna_profiles: "Profiles", dyna_room: "Room", dyna_contacts: "Contacts", dyna_discord: "Discord",
  dyna_workflows: "Workflows", dyna_time: "Time", dyna_usage: "Usage", dyna_context: "Context size", dyna_holds: "Holds",
  dyna_children: "Children", dyna_requests: "Requests", model_instructions: "Model guidance", skills: "Skills", deferred_tools: "Deferred tools",
  tools: "Tools", rules: "Rules", preamble: "System prompt", cwd: "Working folder",
};
export const sectionName = (key: string): string => sectionNames[key] ?? key;

// What a section's change counts, such as "+3 −1", or "removed" for a section the prompt no longer has.
export const sectionChange = ({ change, added, removed }: PromptSectionChange): string =>
  change === "removed" ? "removed" : [added && `+${added}`, removed && `−${removed}`].filter(Boolean).join(" ") || "changed";

// The sections of a prompt update, such as "AGENTS.md and Goal" or "AGENTS.md, Goal and 2 more".
const sectionList = (sections: PromptSectionChange[]): string => {
  const names = sections.map(section => sectionName(section.name));
  return names.length <= 2 ? names.join(" and ") : `${names.slice(0, 2).join(", ")} and ${names.length - 2} more`;
};

// A small stable hash, so two sessions given the same change fold together.
const hash = (text: string): string => {
  let h = 0x811c9dc5;
  for (let i = 0; i < text.length; i++) h = Math.imul(h ^ text.charCodeAt(i), 0x01000193);
  return (h >>> 0).toString(36);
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
    // Only a replaced box loses work, so only it stands in a row of its own.
    case "session.restarted": {
      const who = name(event.body.session);
      if (event.body.previousBox) return say("restart", `${who} got a fresh box. The old workspace stayed on ${event.body.previousHost}. Jobs and unpushed files did not move.`, { tone: "warning", row: true });
      if (event.body.imageUpdated) return say("restart", `${who}'s box restarted on a new image`, { count: [`${who}'s box restarted`, `box restarts for ${who}`] });
      if (event.body.stopped || event.body.refreshed) return say("restart", `${who}'s box restarted`, { count: [`${who}'s box restarted`, `box restarts for ${who}`] });
      return say("restart", `${who}'s box was replaced. Unpushed work in the old volume is gone.`, { tone: "warning", row: true });
    }
    case "session.started": return say("started", `${name(event.body.session)} started`, { count: ["1 session started", "sessions started"] });
    // A close the engine made for its own reason says why, and is no news in the count.
    case "session.closed": return event.body.reason
      ? say("closed", `${name(event.body.session)} closed ${closeReasons[event.body.reason]}`)
      : say("closed", `${name(event.body.session)} closed`, { count: ["1 closed", "closed"] });
    case "session.compacted": {
      const { error, tokensBefore, tokensAfter } = event.body, who = name(event.body.session);
      if (error) return say("compaction", `${who} could not compact its conversation`, { tone: "warning", detail: error, count: [`${who} could not compact`, `failed compactions by ${who}`] });
      const line = tokensBefore && tokensAfter ? `${who} compacted ${thousands(tokensBefore)}${arrow}${thousands(tokensAfter)}` : `${who} compacted its conversation`;
      return say("compaction", line, { count: [line, `compactions by ${who}`] });
    }
    case "session.moved": return say("session", `${name(event.body.session)} moved under ${name(event.body.newParent)}`);
    case "council.changed": return say("session", event.body.member ? `${name(event.body.session)} is on the council` : `${name(event.body.session)} left the council and joined the crew`, { row: true });
    case "vote.asked": return say("question", `${event.from.kind === "owner" ? "You" : name(event.from.session ?? "")} asked the council: ${preview(event.body.question.replaceAll("`", ""))}`, { row: true });
    case "vote.closed": return say("question", event.body.late ? `${(event.body.answers ?? []).map(voteAnswer).join("")} (a late answer to: ${preview(event.body.question.replaceAll("`", ""))})`
      : `The council ${event.body.passed ? "agreed" : "said no"}`, event.body.late ? {} : { row: true });
    case "session.cleared": return say("session", `Cleared ${name(event.body.session)}'s conversation`, { row: true });
    case "session.soul_changed": return say("session", `${event.from.kind === "owner" ? "You" : name(event.from.session ?? "")} changed the SOUL.md of ${name(event.body.session)}`);
    case "session.renamed": return say("session", `${event.body.previous} is now ${event.body.name}`);
    case "session.size_changed": return say("session", `${name(event.body.session)}'s box is now ${event.body.size}`);
    // The engine records a profile or account change for the room, but it is about one session, whose lane shows it.
    case "session.profile_changed": {
      const line = `${name(event.body.session)} is now on ${event.body.profile}`;
      return say("profile", line, { session: event.body.session, count: [line, `model changes for ${name(event.body.session)}`] });
    }
    case "session.account_changed": {
      const line = `${name(event.body.session)} switched to ${event.body.label}`;
      return say("account", line, { session: event.body.session, count: [line, `account switches for ${name(event.body.session)}`] });
    }
    case "session.failed": {
      const failures = event.body.failures ?? [];
      if (!failures.length) return say("session", "A session failed", { ...quiet, tone: "failed" });
      const other = failures.filter(failure => failure.box || failure.cause !== "model_failed");
      const model = failures.filter(failure => !failure.box && failure.cause === "model_failed");
      const lines = [];
      if (other.length) lines.push(`${other.map(failure => failure.name).join(", ")} failed`);
      if (model.length) lines.push(`${model.map(failure => failure.name).join(", ")} failed: ${modelFailureMessage}`);
      return say("session", lines.join(" · "), { ...quiet, tone: "failed" });
    }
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
      if (outcome === "failed") return say("turn", `${who}'s turn failed: ${cause === "model_failed" ? modelFailureMessage : cause ? lower(causes[cause]) : error || "no reason was given"}`, { tone: "failed" });
      if (outcome === "stopped") return say("stopped", `${who}'s turn stopped${final ? "" : " with no reply"}`, { tone: "warning", count: ["1 turn stopped", "turns stopped"] });
      // Jobs still running when a turn ends may finish later, so the words say only that they were left running.
      const left = event.body.shellJobs ?? event.body.jobs?.length ?? 0;
      if (left) return say("background", `${who} finished and left ${left === 1 ? "a job" : `${left} jobs`} running`, { count: [left === 1 ? "1 job left running" : `${left} jobs left running`, "jobs left running", left, event.body.jobs ?? []] });
      return say("turn", `${who} finished${final ? "" : " with no reply"}`);
    }
    // A lane names its session, so the line names only the sections; the row's count names whom it reached.
    case "session.prompt_updated": {
      const sections = event.body.sections ?? [], what = sectionList(sections);
      return say("prompt", ["Prompt update", ...sections.map(section => `${sectionName(section.name)} ${sectionChange(section)}`)].join(" · "), {
        count: [`${name(event.body.session)}'s ${what} updated`, "prompt updates"],
        foldKey: hash(JSON.stringify(sections.map(({ name, change, diff }) => [name, change, diff]))),
        folded: sessions => `${what} updated for ${sessions} sessions`,
      });
    }
    case "tool.failed": return say("tool", `${name(event.body.session)}'s ${event.body.tool} call failed`, { tone: "warning", detail: event.body.error, count: ["1 tool error", "tool errors"] });
    case "shell.job.ended": {
      const who = name(event.body.session), job = event.body.description ? `job "${event.body.description}"` : "job";
      const counted = { count: ["1 job", "jobs"] as [string, string] };
      if (event.body.end.kind === "stopped") return say("job", `${who} stopped its ${job}`, counted);
      return failed(event.body) ? say("job", `${who}'s ${job} failed: ${endCause(event.body, who)}`, { count: ["1 job failed", "jobs failed"], tone: "warning" }) : say("job", `${who}'s ${job} finished`, counted);
    }
    // A running job's check-in is for the session that owns the job.
    case "shell.job.running": return say("job", `${name(event.body.session)}'s ${event.body.description ? `job "${event.body.description}"` : "job"} is still running after ${event.body.ranMinutes} min`, quiet);
    case "op.requested": {
      const by = event.body.by;
      return say("request", `${by.kind === "owner" ? "You" : by.session ? name(by.session) : "Dyna"} ${by.kind === "owner" ? event.body.card.title.replace(/^asks\b/, "ask") : event.body.card.title}${event.body.card.target.name ? ` · ${event.body.card.target.name}` : ""}`);
    }
    case "op.decided": {
      const { by, approved } = event.body.decision, who = by.session ? name(by.session) : "you";
      return say("decision", `${by.session ? who : "You"} ${approved ? "approved" : "denied"} a request`, approved ? { count: [`1 approval by ${who}`, `approvals by ${who}`] } : {});
    }
    case "op.ran": return event.body.state === "failed"
      ? say("request", `A request failed${event.body.result.cause ? `: ${lower(causes[event.body.result.cause])}` : `, exit code ${event.body.result.exitCode}`}`, { tone: "failed" })
      : say("request", "A request ran");
    case "question.asked": return say("question", `${name(event.body.session)} asked you a question`, quiet);
    case "question.answered": return say("question", "You answered a question", quiet);
    case "question.withdrawn": return say("question", `${name(event.body.session)} withdrew a question`, quiet);
    case "image.built": return say("image", `Image for ${event.body.repo} built in ${buildTime(event.body.seconds)}`, { count: ["1 image built", "images built"] });
    // The reason is raw build output (r8); the build log holds it.
    case "image.failed": return say("image", `Image for ${event.body.repo} failed`, { tone: "failed" });
    // A pull request opened on GitHub that no session tracks is for subscribers.
    case "github.pr.opened": {
      const pr = `pull request ${event.body.repo}#${event.body.number}`;
      const url = event.body.url;
      return event.body.session ? say("pr", `${name(event.body.session)} opened ${pr}`, { url, count: ["1 pull request opened", "pull requests opened"] }) : say("pr", `Someone opened ${pr}`, { ...quiet, url });
    }
    // A PR that moved without news, such as CI starting, only updates its state on the rows that show it.
    case "github.pr.changed": {
      const changes = wakingChanges(event.body);
      return say("pr-update", changes.map(changeLine).join(" · "), { feed: changes.length > 0, count: ["1 pull request update", "pull request updates"] });
    }
    // The typed PR events, issue events and default branch events exist for subscribers and sessions; a PR's rows come
    // from github.pr.changed.
    case "github.pr.merged": case "github.pr.closed": case "github.ci.finished": case "git.main_updated": case "git.main_ci_finished": case "github.issue.opened": case "github.comment": case "github.label": case "github.mention": case "github.issue.changed": case "github.issue.closed": return undefined;
    case "service.message": {
      const text = preview(event.body.text);
      return say("feed", `${event.body.service} · ${event.body.author}${text ? `: ${text}` : " (data)"}`, { count: ["1 feed message", "feed messages"] });
    }
    case "service.sent": {
      const who = event.from.kind === "owner" ? "You" : event.from.session ? name(event.from.session) : event.body.service, text = preview(event.body.text);
      return say("sent", `${who} → ${event.body.to} · ${event.body.service}${text ? `: ${text}` : ""}`, { count: ["1 sent to feed", "sent to feed"] });
    }
    case "service.changed": case "service.failed": return undefined;
    // Subscribers hear of server events; no row shows them.
    case "discord.member.joined": case "discord.member.left": case "discord.channel.created": case "discord.channel.updated": case "discord.channel.deleted": case "discord.role.created": case "discord.role.updated": case "discord.role.deleted": return undefined;
    case "grant.expired": return say("request", "A host execution grant expired");
    // The owner reads this feed; a council member may also pause it.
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
    // The first workflows' runs ended with this, and room history keeps them: a plain row, as nothing of the run is left to open.
    case "workflow.ended": return say("workflow", `Workflow ${event.body.name} ${event.body.state}`, { row: true });
    // The run strip and graph show these live updates.
    case "workflow.changed": case "workflow.node": case "workflow.item": return undefined;
    // A list shows in About and the session list.
    case "todo.changed": return undefined;
    // Sessions had goals before they had lists, and a task still starts and ends with one.
    case "goal.set": return say("goal", `New goal: ${event.body.text}`, quiet);
    case "goal.item_changed": return say("goal", `Goal item ${event.body.state}: ${event.body.text}`, quiet);
    case "goal.ended": return say("goal", `Goal ${event.body.state}: ${event.body.summary}`, quiet);
    case "checkin.due": {
      const stalled = event.body.children?.length ?? 0;
      return say("checkin", `Check-in on ${stalled} stalled ${stalled === 1 ? "session" : "sessions"}`, quiet);
    }
    case "box.pressure": return say("memory", event.body.kind === "max" ? "A session reached its memory limit" : "A session is short of memory", { count: ["1 memory warning", "memory warnings"] });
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

// What woke a session, after "woke on", such as "root's post", "your post" or "o/r#7 CI failed". A turn woken by several
// events names the first and counts the rest.
export function wake(inputs: Event[], { name }: NoticeContext): string {
  const [first] = inputs;
  const more = inputs.length > 1 ? ` and ${inputs.length - 1} more` : "";
  const who = first.from.kind === "owner" ? "your" : first.from.session ? `${name(first.from.session)}'s` : "a";
  switch (first.type) {
    case "post.created": return `${who} post${more}`;
    case "question.answered": return `your answer${more}`;
    case "discord.message": return `a Discord message${more}`;
    case "service.message": return `a ${first.body.service} message${more}`;
    case "turn.ended": return `${name(first.body.session)}'s ${first.body.outcome === "failed" ? "failure" : "reply"}${more}`;
    case "session.failed": return `a failure below it${more}`;
    case "shell.job.ended": return `${failed(first.body) ? "a failed job" : "a finished job"}${more}`;
    case "shell.job.running": return `a job check-in${more}`;
    case "github.pr.changed": {
      const [change] = wakingChanges(first.body);
      return `${change ? changeLine(change) : "a pull request update"}${more}`;
    }
    case "github.pr.opened": return `${first.body.repo}#${first.body.number} opening${more}`;
    case "hook.due": case "hook.fired": case "hook.digest": return `a subscription${more}`;
    case "checkin.due": return `a check-in${more}`;
    case "session.started": return `its brief${more}`;
    case "session.restarted": return `a box restart${more}`;
    case "engine.restarted": return `a Dyna restart${more}`;
    case "session.profile_changed": return `a model change${more}`;
    case "op.decided": return `a decision on its request${more}`;
    case "op.ran": return `a request's result${more}`;
    case "notice.posted": case "session.notice": return `a notice${more}`;
    default: return `${inputs.length === 1 ? "an event" : `${inputs.length} events`}`;
  }
}

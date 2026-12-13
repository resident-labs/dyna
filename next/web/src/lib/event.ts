import type { BoxState, Event, ShellJobOutput } from "./contract.gen.ts";

type Check = (value: unknown) => boolean;
const string: Check = value => typeof value === "string";
const number: Check = value => typeof value === "number" && Number.isFinite(value);
const boolean: Check = value => typeof value === "boolean";
const oneOf = (...values: string[]): Check => value => typeof value === "string" && values.includes(value);
const optional = (check: Check): Check => value => value === undefined || check(value);
const nullable = (check: Check): Check => value => value === null || check(value);
const array = (check: Check): Check => value => Array.isArray(value) && value.every(check);
const object = (fields: Record<string, Check>): Check => value => {
  if (typeof value !== "object" || value === null || Array.isArray(value)) return false;
  // The object check above makes string-keyed property access safe.
  const record = value as Record<string, unknown>;
  return Object.entries(fields).every(([key, check]) => check(record[key]));
};

const computerState = oneOf("running", "stopped");
const principal = object({ kind: oneOf("owner", "session", "engine"), session: optional(string) });
const conversation = object({ kind: oneOf("feed", "dm"), session: optional(string) });
const reply = object({ kind: oneOf("final", "post", "none"), target: optional(principal), home: optional(conversation), replyTo: optional(string) });
const usage = object({ model: string, inputTokens: number, outputTokens: number, cacheReadTokens: number, cacheWriteTokens: number });
const card = object({
  title: string, body: optional(string), target: object({ kind: oneOf("repo", "room", "host", "session", "account"), name: string }),
  changes: optional(nullable(array(object({ field: string, old: string, new: string })))),
  command: optional(nullable(array(string))),
});
const state = oneOf("pending", "approved", "denied", "expired", "withdrawn", "done", "failed");
const cause = optional(oneOf("run_timeout", "create_failed", "start_failed", "no_hello", "engine_restarted", "remove_failed", "archive_failed", "grant_inactive", "host_lost", "host_busy", "github_failed", "stale", "interrupted", "internal", "setup_failed", "model_failed", "output_limit", "bad_result", "harness_failed", "set_model_failed", "not_started", "closed", "workflow_failed", "nested_device_missing", "kvm_device_missing"));
// How a shell job ended.
const jobEnd = object({ kind: oneOf("exit", "signal", "stopped"), code: optional(number), signal: optional(string) });
const boxState = oneOf("pending", "creating", "starting", "ready", "stopped", "closing", "deleted", "failed", "lost");
const visual = object({ id: string, version: number, title: string, height: number, allowNet: boolean, banner: string, thumbnail: string,
  shots: nullable(array(object({ width: number, file: string }))), checks: nullable(array(object({
    name: oneOf("renders", "console", "widths", "contrast", "network"), status: oneOf("pass", "warn", "fail", "skip"), detail: optional(string),
  }))) });
const attachment = object({ name: string, media: string, bytes: number, sha256: string, visual: optional(nullable(visual)) });
const prChangeKind = oneOf("ci_failed", "ci_cancelled", "ci_passed", "changes_requested", "approved", "conflict", "merged", "closed", "comment", "metadata", "pushed");
const changeComments = optional(nullable(array(object({ author: string, body: string, url: string, outside: boolean }))));
const names = optional(nullable(array(string)));
// A stored event from before the feeds holds only repo, number, session and url.
const githubAction = object({ repo: string, number: number, kind: optional(oneOf("issue", "pr")), action: optional(string), session: optional(string), actor: optional(string), author: optional(string), url: string, detail: optional(string), text: optional(string), outside: optional(boolean) });
const actions = optional(nullable(array(githubAction)));
const issueChanges = nullable(array(object({ issue: object({ repo: string, number: number, url: string, title: string, author: string, session: string, state: oneOf("open", "closed"), labels: names, assignees: names, milestone: optional(string) }),
  kinds: optional(nullable(array(prChangeKind))), outside: boolean, comments: changeComments, moreComments: optional(number), actions })));
const prSummary = object({ repo: string, number: number, url: string, title: string, author: string, session: string, draft: boolean, state: oneOf("open", "merged", "closed"), head: string,
  review: oneOf("", "approved", "changes_requested", "review_required"), cancelledChecks: optional(array(string)), ci: oneOf("", "none", "pending", "success", "failure", "cancelled"), merge: oneOf("", "clean", "blocked", "behind", "conflict") });
const workflowRun = object({ run: string, room: string, session: string, name: string, description: optional(string), profiles: nullable(array(string)), inbox: optional(boolean), version: number,
  state: oneOf("running", "idle", "done", "failed", "stopped"), status: optional(string), queued: number, running: number, done: number, failed: number, waiting: optional(number), usage,
  started: string, ended: optional(string), result: optional(string) });
const workflowNode = object({ run: string, key: string, seq: number, kind: oneOf("agent", "exec"), label: string, phase: optional(string), lane: optional(string), item: optional(string), name: optional(string),
  profile: optional(string), state: oneOf("queued", "running", "done", "failed", "stopped"), reason: optional(string), agent: optional(string), branch: optional(string), commit: optional(string),
  toolCalls: number, lastActivity: optional(string), usage, started: optional(string), ended: optional(string) });
// An item's data and event are shown, never read field by field, so they pass as they are.
const workflowItem = object({ id: string, name: string, key: optional(string), from: principal, subscription: optional(string), text: optional(string), state: oneOf("waiting", "taken", "done", "failed"),
  run: optional(string), stage: optional(string), reason: optional(string), created: string, ended: optional(string) });
const via = object({ run: string, name: string, node: optional(string), label: optional(string), item: optional(string) });
const bodies: Record<string, Check> = {
  "connect.connector": object({ missing: boolean }),
  "account.failed": object({ accountId: string, reason: oneOf("sign_in_rejected", "refresh_failed"), name: optional(string), signInBy: optional(nullable(string)),
    renewalError: optional(nullable(object({ code: string, httpStatus: optional(number), at: optional(nullable(string)) }))) }),
  "account.quota_low": object({ accountId: string, window: string, remainingPercent: number, floor: number }),
  "post.sent": object({ text: string, target: object({ room: string, roomName: string, sessionName: string }) }),
  "post.created": object({ data: optional(string), dataAttachment: optional(nullable(number)), text: string, home: conversation, source: optional(nullable(object({ room: string, roomName: string, sessionName: string }))), turn: optional(string), mentions: optional(nullable(array(principal))), replyTo: optional(string), clientId: optional(string),
    attachments: optional(nullable(array(attachment))), via: optional(nullable(via)) }),
  "session.restarted": object({ session: string, previousBox: optional(string), previousHost: optional(string), imageUpdated: optional(boolean), stopped: optional(boolean), refreshed: optional(boolean), openGoal: optional(boolean), clientId: optional(string) }),
  "session.started": object({ session: string, name: string, parent: optional(string), profile: string, goal: optional(string), doneWhen: optional(string), brief: optional(string), workflow: optional(boolean) }),
  "session.moved": object({ session: string, newParent: string }),
  "session.cleared": object({ session: string }),
  "session.closed": object({ session: string, reason: optional(oneOf("dormant", "disk")), unheld: optional(nullable(array(string))), folded: optional(nullable(array(object({ goal: string, into: string, item: number })))) }),
  "session.compacted": object({ session: string, turn: string, usage, tokensBefore: optional(number), tokensAfter: optional(number), error: optional(string) }),
  "computer.changed": object({ session: string, to: computerState }),
  "box.changed": object({ box: string, session: string, host: optional(string), from: optional(boxState), to: boxState, cause, reason: optional(string) }),
  "turn.started": object({ session: string, turn: string, inputs: nullable(array(string)) }),
  "turn.ended": object({ data: optional(string), dataAttachment: optional(nullable(number)), session: string, turn: string, outcome: oneOf("completed", "failed", "stopped", "closed"), final: optional(string), attachments: optional(nullable(array(attachment))),
    replies: optional(nullable(array(object({ reply, posted: optional(string) })))), usage, error: optional(string), cause, shellJobs: optional(number) }),
  "conversation.read": object({ room: string, conversation, seq: number }),
  "turn.activity": object({ session: string, turn: string, label: string }),
  "transcript.changed": object({ session: string, turn: string }),
  "op.requested": object({ decider: optional(string), id: string, kind: string, by: principal, class: oneOf("auto", "owner"), card, expires: optional(string) }),
  "op.decided": object({ id: string, state, decision: object({ by: principal, approved: boolean, reason: optional(string), at: string }) }),
  "op.ran": object({ id: string, state, result: object({ exitCode: number, cause, error: optional(string), output: optional(string), outputFile: optional(string) }) }),
  "question.asked": object({ id: string, session: string, text: string, meanwhile: optional(string), blocked: optional(boolean) }),
  "question.answered": object({ id: string, session: string, question: string, answer: string }),
  "question.withdrawn": object({ id: string, session: string }),
  "shell.job.ended": object({ session: string, job: string, tail: string, description: optional(string), end: jobEnd }),
  "shell.job.running": object({ session: string, job: string, ranMinutes: number, tail: string, description: optional(string), quietMinutes: optional(number) }),
  "box.pressure": object({ box: string, kind: oneOf("high", "max") }),
  "engine.restarted": object({ build: string, previousBuild: string, downMillis: number, clean: boolean }),
  "host.disk_low": object({ host: string, freeBytes: number, floorBytes: number }),
  "host.switches_changed": object({ host: string, agents: optional(boolean), ci: optional(boolean) }),
  "grant.expired": object({ grant: string }),
  "discord.member.joined": object({ server: string, user: string, name: string, created: string, bot: optional(boolean) }),
  "discord.member.left": object({ server: string, user: string, name: string, created: string, bot: optional(boolean) }),
  "discord.channel.created": object({ server: string, channel: string, name: string, kind: number, parent: optional(string), parentName: optional(string) }),
  "discord.channel.deleted": object({ server: string, channel: string, name: string, kind: number, parent: optional(string), parentName: optional(string) }),
  "discord.channel.updated": object({ server: string, channel: string, name: string, kind: number, parent: optional(string), parentName: optional(string), changed: nullable(array(string)) }),
  "discord.role.created": object({ server: string, role: string, name: string }),
  "discord.role.deleted": object({ server: string, role: string, name: string }),
  "discord.role.updated": object({ server: string, role: string, name: string, changed: nullable(array(string)) }),
  "github.pr.opened": githubAction,
  "github.pr.merged": githubAction,
  "github.pr.closed": githubAction,
  "github.ci.finished": object({ repo: string, number: number, session: string, url: string, head: string, result: oneOf("", "none", "pending", "success", "failure", "cancelled") }),
  "git.main_updated": object({ repo: string, head: string }),
  "git.main_ci_finished": object({ repo: string, branch: string, sha: string, result: oneOf("success", "failure", "cancelled"), runs: nullable(array(object({ name: string, conclusion: string, url: string }))), runsTruncated: optional(boolean) }),
  "github.issue.opened": githubAction,
  "service.changed": object({ service: string, name: string, host: optional(string), from: optional(string), to: string, reason: optional(string), cause: optional(string) }),
  "service.failed": object({ service: string, name: string, host: optional(string), reason: string, cause: optional(string), detail: optional(string) }),
  "service.message": object({ service: string, id: string, author: string, text: string, data: optional(nullable(() => true)) }),
  "service.sent": object({ service: string, id: string, to: string, text: string, toolCallId: optional(string) }),
  "github.comment": githubAction,
  "github.label": githubAction,
  "github.mention": githubAction,
  "github.pr.changed": object({ session: string, changes: nullable(array(object({ pr: prSummary, kinds: optional(nullable(array(prChangeKind))), failedChecks: optional(nullable(array(string))),
    outside: boolean, comments: changeComments, moreComments: optional(number), actions, push: optional(nullable(object({ before: string, after: string }))) }))), issues: optional(issueChanges) }),
  "github.issue.changed": object({ session: string, changes: issueChanges }),
  "github.issue.closed": githubAction,
  "hook.finished": object({ subscription: string, result: oneOf("passed", "failed", "stopped"), exitCode: number, cause, output: optional(string), failures: optional(number), retryAt: optional(string) }),
  "hook.due": object({ subscription: string }),
  "hook.fired": object({ subscription: string, data: value => value !== undefined }),
  "hook.digest": object({ subscription: string, events: nullable(array(string)), more: optional(number) }),
  "tool.failed": object({ session: string, tool: string, model: optional(string), args: optional(string), error: string }),
  "session.prompt_updated": object({ session: string, turn: optional(string),
    sections: array(object({ name: string, change: oneOf("added", "changed", "removed"), added: number, removed: number, diff: optional(string) })) }),
  "notice.posted": object({ text: string }),
  "session.notice": object({ session: string, text: string }),
  "room.paused": object({}),
  // Whole counts, zero for no limit. The engine allows memBytes past 2^53, about 8 PB; such a limit is skipped here.
  "room.limits_changed": object({ cpus: value => Number.isSafeInteger(value) && Number(value) >= 0, memBytes: value => Number.isSafeInteger(value) && Number(value) >= 0 }),
  "room.resumed": object({}),
  "room.deleting": object({}),
  "room.deleted": object({}),
  "session.profile_changed": object({ session: string, profile: string }),
  "session.size_changed": object({ session: string, size: string }),
  "session.account_changed": object({ session: string, account: string, label: string, previous: optional(string), previousLabel: optional(string) }),
  "session.failed": object({ to: string, failures: nullable(array(object({ session: string, name: string, parent: optional(string), box: optional(boxState), boxId: optional(string), host: optional(string), cause, reason: optional(string) }))) }),
  "goal.set": object({ goal: string, session: optional(string), text: string, doneWhen: optional(string) }),
  "goal.item_changed": object({ goal: string, item: number, parent: optional(number), text: string, state: oneOf("open", "done", "dropped") }),
  "goal.ended": object({ goal: string, session: optional(string), state: oneOf("active", "done", "dropped"), summary: string }),
  "workflow.ended": object({ run: string, session: string, name: string, state: oneOf("running", "done", "failed", "stopped"), steps: optional(number), failed: number, failedSteps: optional(nullable(array(string))), usage }),
  "workflow.step_changed": object({ run: string, session: string, step: object({ key: string, parent: optional(string), kind: oneOf("agent", "run", "post", "workflow", "log"), name: string, phase: optional(string), lane: optional(string), profile: optional(string), more: optional(boolean),
    state: oneOf("running", "done", "failed"), reason: optional(string), transcript: optional(string), usage, started: string, ended: optional(string) }), steps: number, running: number, failed: number }),
  "workflow.status_changed": object({ run: string, session: string, status: string }),
  "workflow.changed": object({ run: workflowRun }),
  "workflow.node": object({ node: workflowNode }),
  "workflow.item": object({ item: workflowItem }),
  "checkin.due": object({ session: string, children: nullable(array(object({ session: string, name: string, parent: optional(string), state: oneOf("idle", "stopped", "blocked"), reason: optional(string),
    idle: number, silent: optional(boolean), asking: optional(boolean), goal: string, text: string, open: number }))) }),
  "image.built": object({ host: string, repo: string, name: string, tag: string, seconds: number }),
  "image.failed": object({ host: string, repo: string, name: string, tag: string, reason: string, logTail: string }),
};

// Every event from events.list and the stream passes here once. An event that does not
// match the contract is skipped with a console warning, so one bad event cannot block a room.
export function decodeEvent(value: unknown): Event | undefined {
  if (typeof value !== "object" || value === null || Array.isArray(value)) return skip(value);
  // JSON objects have string keys; the checks below validate the generated event shape.
  const record = value as Record<string, unknown>;
  const body = typeof record.type === "string" && Object.hasOwn(bodies, record.type) ? bodies[record.type] : undefined;
  // Live-only events are never stored and have seq 0.
  if (!Number.isSafeInteger(record.seq) || Number(record.seq) < (record.type === "turn.activity" || record.type === "conversation.read" || record.type === "transcript.changed" || record.type === "workflow.step_changed" || record.type === "workflow.status_changed" || record.type === "workflow.changed" || record.type === "workflow.node" || record.type === "workflow.item" ? 0 : 1) || !string(record.id) ||
      !string(record.at) || !optional(string)(record.room) || !principal(record.from) || !body?.(record.body)) {
    return skip(value);
  }
  // The validators above cover every member of the generated Event union.
  return value as Event;
}

const shellOutput = object({ job: string, command: string, running: boolean, exitCode: number, text: string, reset: optional(boolean),
  started: string, ended: optional(string), description: optional(string), host: optional(string), end: optional(nullable(jobEnd)) });
// Each message of /v1/shell/watch passes here once; one that does not match is skipped like an event.
export function decodeShellOutput(value: unknown): ShellJobOutput | undefined {
  // The check covers every field of the generated type.
  return shellOutput(value) ? value as ShellJobOutput : skip(value);
}

// Why a pending box waits: the reasons admission names (next/box/admission.go). A box reason, in box.changed or
// session.list, is free text for other states and for a create that will retry, so any other text gives no reason.
const pendingReasons = ["cpu", "memory", "disk", "room-limit", "no-ready-host", "room-host", "invalid-size", "pool-node", "pool-failed", "gpu", "no-gpu"] as const;
export type PendingReason = typeof pendingReasons[number];
export const pendingReason = (to: BoxState, reason?: string): PendingReason | undefined =>
  to === "pending" ? pendingReasons.find(item => item === reason) : undefined;

function skip(value: unknown): undefined {
  console.warn("Skipped an event that does not match the contract", value);
  return undefined;
}

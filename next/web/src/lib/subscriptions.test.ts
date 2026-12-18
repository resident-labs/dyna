import { test } from "node:test";
import assert from "node:assert/strict";
import type { SubscriptionInfo } from "./contract.gen.ts";
import { hookName, sessionSubscriptions, subscriptionAction, subscriptionKind, subscriptionRows, subscriptionState, subscriptionSummary, subscriptionWhen } from "./subscriptions.ts";

const run = { command: ["bash", "watch.sh"], image: "base", size: "small" as const };
const info = (subscription: Partial<SubscriptionInfo["subscription"]>, rest: Partial<SubscriptionInfo> = {}): SubscriptionInfo =>
  ({ waiting: 0, subscription: { id: "sub_a", scope: "room", ...subscription }, ...rest });

test("a subscription says when it fires", () => {
  assert.equal(subscriptionWhen(info({ every: "30m" })), "Every 30 min");
  assert.equal(subscriptionWhen(info({ every: "2h" })), "Every 2 h");
  assert.equal(subscriptionWhen(info({ every: "1h30m" })), "Every 90 min");
  assert.equal(subscriptionWhen(info({ every: "1m30s" })), "Every 2 min");
  assert.equal(subscriptionWhen(info({ on: ["notice.posted", "github.pr.merged"] })), "On notice.posted, github.pr.merged");
  assert.equal(subscriptionWhen(info({ on: ["github.ci.finished", "notice.posted", "github.pr.closed"] })), "On 3 events");
});

test("a subscription says what it does", () => {
  const name = (session: string) => session === "ses_root" ? "root" : "?";
  assert.equal(subscriptionAction(info({ run }), name), "Runs bash watch.sh");
  assert.equal(subscriptionAction(info({ wake: "ses_root" }), name), "Wakes root");
  assert.equal(subscriptionAction(info({ inbox: "pr-review", on: ["github.pr.changed"] }), name), "Feeds inbox pr-review");
  const [feeds, wakes] = subscriptionRows([info({ id: "sub_w", wake: "ses_root" }), info({ id: "sub_i", inbox: "pr-review" })], name);
  assert.deepEqual([feeds.name, feeds.wake, wakes.name, wakes.wake], ["Feeds inbox pr-review", false, "Wakes root", true]);
  assert.equal(subscriptionAction(info({ workflow: { script: "serve(async () => {});" } }), name), "Runs workflow");
});

test("a paused inbox feed and a disabled v1 workflow subscription stay listed, and a disabled wake does not", () => {
  const name = (session: string) => session === "ses_root" ? "root" : "?";
  const list = [info({ id: "sub_w", wake: "ses_root" }, { disabled: true }), info({ id: "sub_i", inbox: "pr-review" }, { disabled: true }),
    info({ id: "sub_v1", workflow: { script: "serve(async () => {});" } }, { disabled: true })];
  assert.deepEqual(subscriptionRows(list, name).map(row => [row.name, row.state]), [["Feeds inbox pr-review", "Disabled"], ["Runs workflow", "Disabled"]]);
  assert.equal(subscriptionSummary(list).count, 2);
});

test("a subscription's state puts the worst news first", () => {
  assert.equal(subscriptionState(info({}, { disabled: true, failures: 2 })), "Disabled");
  assert.equal(subscriptionState(info({}, { running: true, failures: 2 })), "Running");
  assert.equal(subscriptionState(info({}, { failures: 2, last: "failed" })), "Failing, 2 in a row");
  assert.equal(subscriptionState(info({}, { last: "passed" })), "Passing");
  assert.equal(subscriptionState(info({})), "");
});

test("a hook reads as the script it runs, with the arguments apart", () => {
  assert.deepEqual(hookName(["bash", "author-watch.sh", "levzzz5154", "3"]), { name: "Author watch", args: ["levzzz5154", "3"] });
  assert.deepEqual(hookName(["bash", "upstream-watch.sh"]), { name: "Upstream watch", args: [] });
  assert.deepEqual(hookName(["python3", "-u", "/box/shared/hooks/sample_repo_watch.py", "--fast"]), { name: "Sample repo watch", args: ["--fast"] });
  assert.deepEqual(hookName(["/usr/bin/env", "DEBUG=1", "node", "tools/check-prs.mjs"]), { name: "Check prs", args: [] });
  assert.deepEqual(hookName(["/box/hooks/watch-feed"]), { name: "Watch feed", args: [] });
  assert.deepEqual(hookName(["./run"]), { name: "Run", args: [] });
  assert.deepEqual(hookName(["make", "ci"]), { name: "Make", args: ["ci"] });
});

test("a shell line reads as the script inside it, or its first command", () => {
  assert.deepEqual(hookName(["bash", "-c", "cd /box/shared && bash mention-watch.sh room 2"]), { name: "Mention watch", args: ["room", "2"] });
  assert.deepEqual(hookName(["bash", "-lc", "A=1 python3 'x.py'"]), { name: "X", args: [] });
  assert.equal(hookName(["sh", "-c", "curl -s https://example.com | grep ok"]).name, "Curl");
});

test("a hook with no command still has a name", () => {
  assert.deepEqual(hookName([]), { name: "Hook", args: [] });
  assert.deepEqual(hookName(null), { name: "Hook", args: [] });
  assert.deepEqual(hookName(["bash"]), { name: "Hook", args: [] });
});

const hook = (rest: Partial<SubscriptionInfo> = {}, command = ["bash", "watch.sh"]) => info({ run: { ...run, command }, every: "15m" }, rest);
const wake = (rest: Partial<SubscriptionInfo> = {}) => info({ wake: "ses_root", on: ["notice.posted"] }, rest);
const summary = (list: SubscriptionInfo[]) => { const line = subscriptionSummary(list); return [line.count, line.health].filter(Boolean).join(", "); };

test("the line counts every row the list shows, and says how the hooks stand", () => {
  assert.equal(summary(Array.from({ length: 6 }, () => hook({ last: "passed" }))), "6, all passing");
  assert.equal(summary([hook({ last: "passed" })]), "1, all passing");
  assert.equal(summary([...Array.from({ length: 5 }, () => hook({ last: "passed" })), hook({ last: "failed", failures: 1 })]), "6, 1 failing");
  assert.equal(subscriptionSummary([hook({ last: "failed", failures: 3 })]).failing, true);
});

test("the count matches the list, wakes and disabled hooks included", () => {
  // The owner's case: 3 hooks on and 8 more rows of wakes and disabled hooks read "3 hooks" over a list of 11.
  const list = [...Array.from({ length: 3 }, () => hook({ last: "passed" })), ...Array.from({ length: 6 }, () => wake()), hook({ disabled: true }), hook({ disabled: true }), wake({ disabled: true })];
  assert.equal(subscriptionRows(list, () => "root").length, 11);
  assert.equal(summary(list), "11, all passing");
});

test("a hook that has not run keeps the line from saying all passing", () => {
  assert.equal(summary([hook({ last: "passed" }), hook()]), "2");
});

test("a running hook is still judged by its last result", () => {
  assert.equal(summary([hook({ running: true, last: "passed" })]), "1, all passing");
  assert.equal(summary([hook({ running: true, failures: 2, last: "failed" })]), "1, 1 failing");
});

test("a disabled hook never fails the line, and only hooks pass", () => {
  assert.equal(summary([hook({ last: "passed" }), hook({ disabled: true, failures: 4, last: "failed" }), wake(), wake({ disabled: true })]), "3, all passing");
  assert.equal(summary([wake(), wake()]), "2");
  assert.equal(summary([hook({ disabled: true }), wake({ disabled: true })]), "1");
  assert.equal(summary([]), "");
});

test("the list spells out every event that fires a row, and a hook's whole command", () => {
  const many = info({ on: ["github.ci.finished", "notice.posted", "github.pr.closed"], where: ["repo=o/r"], wake: "ses_root" });
  const [row] = subscriptionRows([many], () => "root");
  assert.equal(row.when, "On 3 events where repo=o/r");
  assert.equal(row.fires, "On github.ci.finished, notice.posted, github.pr.closed where repo=o/r");
  assert.equal(subscriptionRows([hook()], () => "root")[0].command, "bash watch.sh");
});

test("a disabled wake stays out of the list", () => {
  assert.deepEqual(subscriptionRows([wake(), wake({ disabled: true })], () => "root").map(row => row.state), [""]);
});

test("the list puts failures first, then hooks, then wakes, and disabled rows last", () => {
  const rows = subscriptionRows([
    hook({ disabled: true }, ["bash", "old-watch.sh"]), wake(), hook({ last: "passed" }, ["bash", "plain-watch.sh"]), hook({ failures: 2, last: "failed" }, ["bash", "bad-watch.sh"]),
  ], () => "root");
  assert.deepEqual(rows.map(row => row.name), ["Bad watch", "Plain watch", "Wakes root", "Old watch"]);
  assert.deepEqual(rows.map(row => row.state), ["Failing, 2 in a row", "", "", "Disabled"]);
  assert.deepEqual(rows.map(row => row.failing), [true, false, false, false]);
});

test("a row names its script, keeps the raw line for its tooltip, and tells apart two runs of one script", () => {
  const rows = subscriptionRows([hook({}, ["bash", "author-watch.sh", "levzzz5154", "3"]), hook({}, ["bash", "author-watch.sh", "Sylviromi"]), hook({}, ["bash", "solo.sh", "x"])], () => "root");
  assert.deepEqual(rows.map(row => [row.name, row.detail]), [["Author watch", "levzzz5154"], ["Author watch", "Sylviromi"], ["Solo", ""]]);
  assert.equal(rows[0].title, "Runs bash author-watch.sh levzzz5154 3");
  assert.equal(rows[0].when, "Every 15 min");
});

test("each subscription is tagged by kind: on event, schedule, or digest", () => {
  assert.equal(subscriptionKind(info({ on: ["service.message"], where: ["service=agent-chat"], wake: "ses_sunrise" })), "on event");
  assert.equal(subscriptionKind(info({ every: "30m", run })), "schedule · 30 min");
  assert.equal(subscriptionKind(info({ every: "2h", run })), "schedule · 2 h");
  assert.equal(subscriptionKind(info({ on: ["github.pr.opened"], every: "20m", wake: "ses_root" })), "digest · 20 min");
  assert.equal(subscriptionWhen(info({ on: ["github.pr.opened"], every: "20m", wake: "ses_root" }), true), "On github.pr.opened, every 20 min");
  const rows = subscriptionRows([
    info({ id: "sub_1", on: ["service.message"], wake: "ses_sunrise" }),
    info({ id: "sub_2", every: "15m", run }),
    info({ id: "sub_3", on: ["github.comment"], every: "20m", wake: "ses_root" }),
  ], id => id === "ses_sunrise" ? "sunrise" : "root");
  assert.deepEqual(rows.map(r => [r.id, r.kind]), [
    ["sub_2", "schedule · 15 min"],
    ["sub_1", "on event"],
    ["sub_3", "digest · 20 min"],
  ]);
});

test("sessionSubscriptions gives root every room subscription and filters non-root sessions to their own", () => {
  const roomHook = info({ id: "sub_hook", scope: "room", every: "15m", run });
  const roomInbox = info({ id: "sub_inbox", scope: "room", on: ["github.pr.changed"], inbox: "pr-review" });
  const rootWake = info({ id: "sub_root_wake", scope: "room", on: ["notice.posted"], wake: "ses_root" });
  const childRoomWake = info({ id: "sub_child_room_wake", scope: "room", on: ["service.message"], wake: "ses_child" });
  const childSelfWake = info({ id: "sub_child_self", scope: "session", session: "ses_child", wake: "ses_child", every: "15m" });
  const childScopedParentWake = info({ id: "sub_child_to_parent", scope: "session", session: "ses_child", wake: "ses_root", on: ["notice.posted"] });
  const otherChildWake = info({ id: "sub_other_child", scope: "session", session: "ses_other", wake: "ses_other", every: "30m" });
  const list = [roomHook, roomInbox, rootWake, childRoomWake, childSelfWake, childScopedParentWake, otherChildWake];

  assert.deepEqual(sessionSubscriptions(list, "ses_root", true).map(s => s.subscription.id), list.map(s => s.subscription.id));
  assert.deepEqual(
    sessionSubscriptions(list, "ses_child", false).map(s => s.subscription.id),
    ["sub_child_room_wake", "sub_child_self", "sub_child_to_parent"],
  );
  assert.deepEqual(
    sessionSubscriptions(list, "ses_other", false).map(s => s.subscription.id),
    ["sub_other_child"],
  );

  const empty = sessionSubscriptions([roomHook, roomInbox, rootWake, otherChildWake], "ses_child", false);
  assert.deepEqual(empty, []);
  assert.equal(subscriptionSummary(empty).count, 0);

  const onlyDisabledWake = sessionSubscriptions([info({ id: "sub_off", scope: "session", session: "ses_child", wake: "ses_child", every: "15m" }, { disabled: true })], "ses_child", false);
  assert.equal(subscriptionSummary(onlyDisabledWake).count, 0);
});

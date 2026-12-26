import { test } from "node:test";
import { strict as assert } from "node:assert";
import { closeNote, descendants, handNote, holdRows, sessionActions, sessionTree } from "./session-tree.ts";
import type { Responsibility, SessionStarted } from "./contract.gen.ts";
import type { Status } from "./status.ts";

test("a session's actions follow what the engine takes", () => {
  assert.deepEqual(sessionActions("ada", undefined, false), ["rename", "clear"]);
  assert.deepEqual(sessionActions("ada", undefined, false, "ready", true), ["rename"]);
  assert.deepEqual(sessionActions("ada", undefined, true, "failed"), ["rename", "stop", "restart"]);
  assert.deepEqual(sessionActions("ada", "root", false, "ready"), ["rename", "move", "clear", "close"]);
  assert.deepEqual(sessionActions("ada", "root", false, "ready", true), ["rename", "move", "close"]);
  assert.deepEqual(sessionActions("ada", "root", true, "failed"), ["rename", "move", "stop", "restart", "close"]);
  assert.deepEqual(sessionActions("root", undefined, false), ["clear"]);
});

test("the list holds what shows nowhere else, one row per kind", () => {
  const needs = (kind: Responsibility["kind"], id?: string): Responsibility => ({ kind, group: "needs_box", id });
  const owes = (kind: Responsibility["kind"], id?: string, blocked?: boolean): Responsibility => ({ kind, group: "owes_work", id, blocked });
  const line = (rows: ReturnType<typeof holdRows>) => rows.map(row => `${row.label} ${row.count}`);
  assert.deepEqual(holdRows([]), []);
  assert.deepEqual(holdRows([needs("turn", "turn_1"), needs("shell_job", "job_7f3b"), needs("host_job", "job_7c31"), owes("todo", "2")]), [], "the thread, the header and the goals show these");
  assert.deepEqual(line(holdRows([needs("terminal"), owes("pr", "o/r#6")])), ["Terminal 1", "PR 1"]);
  assert.deepEqual(line(holdRows([owes("child", "a"), owes("pr", "o/r#6"), owes("child", "b")])), ["Child sessions 2", "PR 1"]);
  assert.deepEqual(line(holdRows([owes("child"), owes("child")])), ["Child sessions 2"]);
});

test("a row counts exactly the items it lists", () => {
  const owes = (kind: Responsibility["kind"], id?: string): Responsibility => ({ kind, group: "owes_work", id });
  const many = [...Array.from({ length: 11 }, (_, i) => owes("child", `c${i}`)), owes("pr", "o/r#1"), owes("pr", "bad id"), owes("question")];
  for (const row of holdRows(many)) assert.equal(row.count, row.items.length, row.kind);
  assert.deepEqual(holdRows(many).map(row => row.count), [11, 2, 1]);
});

test("only a row whose items have names opens a list", () => {
  const owes = (kind: Responsibility["kind"], id?: string): Responsibility => ({ kind, group: "owes_work", id });
  assert.deepEqual(holdRows([owes("terminal"), owes("question", "q1"), owes("child")]).map(row => [row.kind, row.opens]), [["terminal", false], ["question", true], ["child", false]]);
});

test("PRs and issues link to GitHub by their whole name", () => {
  const owes = (kind: Responsibility["kind"], id?: string): Responsibility => ({ kind, group: "owes_work", id });
  const [prs, issues] = holdRows([owes("pr", "o/r#6"), owes("pr", "o/r#7"), owes("issue", "o/r#8"), owes("issue", "o/s#9"), owes("issue", "not a ref")]);
  assert.deepEqual(prs.items, [{ label: "o/r#6", href: "https://github.com/o/r/pull/6", blocked: false }, { label: "o/r#7", href: "https://github.com/o/r/pull/7", blocked: false }]);
  assert.deepEqual(issues.items.map(item => [item.label, item.href]), [["o/r#8", "https://github.com/o/r/issues/8"], ["o/s#9", "https://github.com/o/s/issues/9"], ["not a ref", undefined]]);
});

test("a child links to its session, and one it cannot find stays text", () => {
  const owes = (id: string): Responsibility => ({ kind: "child", group: "owes_work", id });
  const href = (name: string) => name === "lead" ? "/r/room/s/ses_lead" : undefined;
  assert.deepEqual(holdRows([owes("lead"), owes("gone")], href)[0].items, [{ label: "lead", href: "/r/room/s/ses_lead", internal: true, blocked: false }, { label: "gone", blocked: false }]);
});

test("a kind with a blocked item says so", () => {
  const rows = holdRows([{ kind: "question", group: "owes_work", id: "q1" }, { kind: "question", group: "owes_work", id: "q2", blocked: true }]);
  assert.deepEqual(rows.map(row => [row.label, row.count, row.blocked, row.items.map(item => item.blocked)]), [["Questions", 2, true, [false, true]]]);
});

test("a close counts children as sessions", () => {
  assert.equal(handNote([{ kind: "child", group: "owes_work", id: "a" }, { kind: "child", group: "owes_work", id: "b" }], "root"), "This hands 2 child sessions to root.");
});

test("a close says what it hands over", () => {
  const pr = { kind: "pr", group: "owes_work", id: "o/r#1" } as const, issue = { kind: "issue", group: "owes_work", id: "o/r#2" } as const;
  assert.equal(handNote([], "root"), "");
  assert.equal(handNote([pr], "lead"), "This hands 1 PR to lead.");
  assert.equal(handNote([pr, pr, issue], "root"), "This hands 2 PRs and 1 issue to root.");
  assert.equal(handNote([pr], "root"), "This hands 1 PR to root.");
});

test("a close names what it takes along", () => {
  const item = (session: string, parent?: string): SessionStarted => ({ session, parent, name: session, profile: "p" });
  assert.deepEqual(descendants([item("root"), item("a", "root"), item("b", "a"), item("c", "root")], "root"), ["a", "c", "b"]);
  assert.equal(closeNote([]), "If its box is running, what it has not pushed is saved as a diff first; otherwise it is lost.");
  assert.equal(closeNote(["a", "b"]), "Also closes a and b. If a box is running, what it has not pushed is saved as a diff first; otherwise it is lost.");
  assert.equal(closeNote(["a", "b", "c"]), "Also closes a, b and 1 more. If a box is running, what it has not pushed is saved as a diff first; otherwise it is lost.");
});

test("tree keeps focus visible and reports urgent folded descendants", () => {
  const item = (session: string, parent?: string): SessionStarted => ({ session, parent, name: session, profile: "p" });
  const sessions = [item("root"), item("a", "root"), item("b", "a"), item("c", "root"), item("d", "root"), item("orphan", "missing")];
  const own = new Map<string, Status>(sessions.map(s => [s.session, s.session === "b" ? "waiting" : "idle"]));
  const rows = sessionTree(sessions, own, () => false, "c", new Set(["a"]), new Set());
  assert.deepEqual(rows.map(row => row.kind === "session" ? [row.session.session, row.depth, row.hidden, row.dot] : row.kind === "idle" ? [row.kind, row.count] : [row.label]), [
    ["root", 0, 0, "idle"], ["a", 1, 1, "waiting"], ["c", 1, 0, "idle"], ["d", 1, 0, "idle"], ["orphan", 0, 0, "idle"],
  ]);
  const grouped = sessionTree(sessions, own, () => false, undefined, new Set(), new Set());
  assert.ok(grouped.some(row => row.kind === "idle" && row.count === 2 && !row.open));
  const starting = sessionTree(sessions, own, id => id === "d", undefined, new Set(), new Set());
  assert.ok(starting.some(row => row.kind === "session" && row.session.session === "d"));
});

test("a council's room lists its members, then its crew as families, with resting families folded", () => {
  const item = (session: string, parent?: string): SessionStarted => ({ session, parent, name: session, profile: "p" });
  const sessions = [item("ada"), item("otis"), item("solo", "otis"), item("lead", "ada"), item("first", "lead"), item("deep", "first"), item("last", "lead"), item("idle", "otis"), item("under", "idle")];
  const own = new Map<string, Status>([["solo", "working"], ["deep", "waiting"], ["last", "working"]]);
  const shape = (open: string[]) => sessionTree(sessions, own, () => false, undefined, new Set(), new Set(open))
    .map(row => row.kind === "session" ? [row.session.session, row.guides, row.stem] : row.kind === "idle" ? ["resting", row.count] : [row.label, row.note]);
  // The most urgent one in a family places it, and a resting parent stays above a child that works.
  const closed = [["Council", undefined], ["ada", [], false], ["otis", [], false], ["Crew", "2 working"],
    ["lead", [], true], ["first", [true], true], ["deep", [true, false], false], ["last", [false], false], ["solo", [], false], ["resting", 2]];
  assert.deepEqual(shape([]), closed);
  assert.deepEqual(shape(["crew"]), [...closed, ["idle", [], true], ["under", [false], false]]);
  // Opening a session in a resting family brings the family out, above the fold.
  const later = [...sessions, item("open", "otis"), item("child", "open")];
  const rows = sessionTree(later, own, () => false, "child", new Set(), new Set()).map(row => row.kind === "session" ? row.session.session : row.kind === "idle" ? row.count : row.label);
  assert.deepEqual(rows.slice(-4), ["solo", "open", "child", 2]);
});

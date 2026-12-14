import { test } from "node:test";
import assert from "node:assert/strict";
import type { Json } from "./json.ts";
import { jsonFields, reading } from "./fields.ts";

test("a result reads as text or as fields, never as JSON", () => {
  assert.deepEqual(reading("All done"), { text: "All done" });
  assert.deepEqual(reading("42"), { text: "42" });
  assert.deepEqual(reading("{not json"), { text: "{not json" });
  assert.deepEqual(reading(`{"found":2}`), { fields: [{ label: "Found", kind: "text", text: "2" }] });
  assert.deepEqual(reading(`{"token": [masked], "ok": true}`), { fields: [{ label: "Token", kind: "text", text: "[masked]" }, { label: "Ok", kind: "text", text: "Yes" }] });
});


test("scalars read as labelled rows with plain words", () => {
  const sha = "18b5fa2b8d9825dcdd238bbdcb671334c70eb35b";
  assert.deepEqual(jsonFields({ filesChanged: 1200, tests_passed: true, "dry-run": false, prUrl: "https://github.com/a/b/pull/1", durationMs: 90_000, nothing: null, blank: "", none: [], commit: "18b5fa2", head: sha, targetBranch: "v2/x", at: "2026-01-01T10:00:00Z" }).map(({ label, ...rest }) => [label, rest.kind, "text" in rest ? rest.kind === "text" && rest.text.length > 0 : true]), [
    ["Files changed", "text", true], ["Tests passed", "text", true], ["Dry run", "text", true], ["PR URL", "link", true], ["Duration", "text", true], ["Commit", "commit", true], ["Head", "commit", true], ["Target branch", "branch", true], ["At", "text", true],
  ]);
  assert.deepEqual(jsonFields({ durationMs: 90_000, count: 1200, ok: false }).map(item => item.kind === "text" && item.text), ["1m 30s", (1200).toLocaleString(), "No"]);
});


test("lists read as text, objects as groups, and a deep or long value says how much there is", () => {
  const value = {
    short: ["a", "b"],
    files: ["next/web/src/lib/workflows/workflow.ts", "next/web/src/lib/ui/Fields.svelte", "next/web/src/lib/fields.ts"],
    many: Array.from({ length: 25 }, (_, i) => `item ${i}`),
    people: Array.from({ length: 12 }, (_, i) => ({ name: `p${i}` })),
    reviews: [{ path: "a.go", score: 3 }, { score: 4 }],
    totals: { passed: 3, nested: { deeper: { deepest: { x: 1, y: 2 }, list: [{ a: 1 }] } } },
    report: "x".repeat(5000),
    quoted: `{"inner":[1,2]}`,
  };
  const [short, files, many, people, reviews, totals, report, quoted] = jsonFields(value as Json);
  assert.deepEqual(short, { label: "Short", kind: "list", inline: true, items: [{ label: "", kind: "text", text: "a" }, { label: "", kind: "text", text: "b" }] });
  assert.equal(files.kind === "list" && files.inline, false);
  assert.deepEqual([many.kind, many.kind === "text" && many.text], ["text", "25 items"]);
  assert.deepEqual([people.kind, people.kind === "text" && people.text], ["text", "12 items"]);
  assert.deepEqual(reviews, { label: "Reviews", kind: "group", fields: [{ label: "a.go", kind: "group", fields: [{ label: "Score", kind: "text", text: "3" }] }, { label: "2", kind: "group", fields: [{ label: "Score", kind: "text", text: "4" }] }] });
  assert.deepEqual(totals, { label: "Totals", kind: "group", fields: [{ label: "Passed", kind: "text", text: "3" }, { label: "Nested", kind: "group", fields: [{ label: "Deeper", kind: "group", fields: [{ label: "Deepest", kind: "text", text: "2 fields" }, { label: "List", kind: "text", text: "1 item" }] }] }] });
  assert.deepEqual(report, { label: "Report", kind: "text", text: `${(5000).toLocaleString()} characters` });
  assert.equal(quoted.kind, "group");
  assert.deepEqual(jsonFields([{ path: "a" }, { path: "b" }]), [{ label: "Items", kind: "group", fields: [{ label: "", kind: "text", text: "a" }, { label: "", kind: "text", text: "b" }] }]);
});

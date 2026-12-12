// Run against Vite: node test/transcript-tools.browser.mjs /path/to/playwright/index.mjs
// Opening a tool with long arguments must not fetch an empty result before it exists.
import assert from "node:assert/strict";
const { chromium } = await import(process.argv[2]);
const browser = await chromium.launch({ executablePath: "/usr/bin/chromium", args: ["--no-sandbox"] });
const at = "2026-11-13T09:28:00Z", ended = "2026-11-13T09:28:03Z";
const run = { run: "wf-inbox", session: "crew", room: "r", name: "field-guide", state: "running", running: 1, usage: {}, started: at };
const node = { run: run.run, key: "routes", seq: 1, label: "Route distances", kind: "agent", state: "running", agent: "agent", toolCalls: 2, usage: {}, started: at };
const script = "const routes = [\n" + Array.from({ length: 500 }, (_, i) => `  { id: ${i + 1}, distance: ${200 + i} },\n`).join("") + "];\nreturn routes.length;";
const command = "python measure.py <<'ROUTES'\n" + Array.from({ length: 500 }, (_, i) => `segment-${i + 1},${200 + i},${100 + i}\n`).join("") + "ROUTES";
const args = JSON.stringify({ command });
for (const workflow of [true, false]) {
  const page = await browser.newPage({ viewport: { width: 1000, height: 940 } });
  page.setDefaultTimeout(5000);
  await page.addInitScript(() => { window.EventSource = class extends EventTarget { constructor() { super(); window.events = this; } close() {} }; });
  const calls = [], errors = [];
  page.on("pageerror", error => errors.push(String(error)));
  const id = workflow ? node.agent : "dm";
  const tools = [
    { turn: id, kind: "tool", at, more: true, id: "measure", tool: "bash", arguments: args.slice(0, 8192) },
    { turn: id, kind: "tool", at, more: true, id: "count", index: 1, tool: "codemode", script: script.slice(0, 8192) },
  ];
  const output = { measure: "Total distance: 224.75 km", count: "500 routes checked" };
  const turn = { id, started: at, items: tools };
  await page.route("**/v1/**", route => {
    const method = new URL(route.request().url()).pathname.slice(4);
    const { item, part } = route.request().postDataJSON();
    if (method === "transcript.read" && item) {
      calls.push([item, part]);
      const chunk = part === "script" ? script : part === "arguments" ? args : tools.find(t => t.id === item).ended ? output[item] : "";
      return route.fulfill({ json: { chunk } });
    }
    const json = method === "workflow.status" ? { run, nodes: [node] } : method === "workflow.node" ? { detail: "Check the route distances and count the trail segments." } : method === "transcript.read" ? { turns: [turn] } : {};
    return route.fulfill({ json });
  });
  await page.goto("http://localhost:5173/test/" + (workflow ? "run-graph.html?live&node=routes" : "workflow-data.html?transcript"));
  if (!workflow) await page.evaluate(async () => (await import("/src/lib/stream.ts")).stream(undefined, () => 0, () => {}));
  await page.locator("details.entry summary").click();
  await page.locator(".script-group summary").click();
  await page.waitForLoadState("networkidle");
  assert.deepEqual(calls.sort(), [["count", "script"], ["measure", "arguments"]]);
  for (const item of tools) {
    if (workflow) output[item.id] += "\n" + "Verified segment.\n".repeat(80) + "End of " + item.id;
    Object.assign(item, { ended, output: output[item.id].slice(0, 1024) });
  }
  await page.evaluate(event => window.events.onmessage({ data: JSON.stringify(event) }), {
    type: "transcript.changed", body: { session: "crew", turn: id }, seq: 0, at: ended, id: "", from: { kind: "engine" },
  });
  for (const [selector, item] of [["details.entry", "measure"], [".script-group", "count"]]) {
    const row = page.locator(selector);
    await row.getByText(output[item].split("\n")[0], { exact: false }).waitFor();
    if (workflow) {
      await row.getByText("Show all", { exact: true }).last().click();
      await row.getByText("End of " + item, { exact: false }).waitFor();
    }
  }
  assert.deepEqual(errors, []);
  await page.close();
}
await browser.close();

// Invented graph in a production build: node test/workflow-editor.browser.mjs /path/to/playwright/index.mjs
import assert from "node:assert/strict";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { build, preview } from "vite";
import { svelte } from "@sveltejs/vite-plugin-svelte";

// Vite dev injects styles. Build the fixture to exercise the engine's actual CSP, including CodeMirror's own styles.
const csp = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; img-src 'self' blob: data:; connect-src 'self'; frame-ancestors 'none'";
const outDir = await mkdtemp(join(tmpdir(), "workflow-editor-"));
await build({ configFile: false, plugins: [svelte()], logLevel: "error", build: { outDir, target: "es2022", rollupOptions: { input: "test/run-graph.html" } } });
const server = await preview({ configFile: false, build: { outDir }, preview: { headers: { "Content-Security-Policy": csp } } });
const { chromium } = await import(process.argv[2]);
const browser = await chromium.launch({ executablePath: "/usr/bin/chromium", args: ["--no-sandbox"] });
const at = "2026-11-13T09:28:00Z", script = `export const meta = { name: 'guide', profiles: ['astra'] }\nreturn await agent('Read the trail map')`;
const initial = { run: "wf-inbox", name: "guide", room: "r", session: "s", version: 3, state: "running", queued: 0, running: 1, done: 0, failed: 0, profiles: ["astra"], usage: { model: "", inputTokens: 0, outputTokens: 0, cacheReadTokens: 0, cacheWriteTokens: 0 }, started: at };
for (const width of [1280, 390]) {
  const phone = width === 390;
  const page = await browser.newPage({ viewport: { width, height: 800 }, isMobile: phone, hasTouch: phone });
  page.setDefaultTimeout(6000);
  const calls = [], errors = [], modules = [];
  page.on("pageerror", error => errors.push(String(error)));
  page.on("request", request => { if (request.url().includes("workflow-editor-")) modules.push(request.url()); });
  page.on("console", message => { if (message.type() === "error" && message.text().includes("Content Security Policy")) errors.push(message.text()); });
  await page.addInitScript(() => { window.EventSource = class extends EventTarget { constructor() { super(); window.stream = this; } close() {} }; });
  let run = initial, source = script, refusal, failRead = false;
  const changed = () => page.evaluate(run => window.stream.onmessage({ data: JSON.stringify({ type: "workflow.changed", body: { run }, seq: 0, id: "", at: run.started, from: { kind: "engine" } }) }), run);
  const requests = name => calls.filter(call => call.method === name).map(call => call.body);
  await page.route("**/v1/**", route => {
    const method = new URL(route.request().url()).pathname.slice(4), body = route.request().postDataJSON();
    calls.push({ method, body });
    if (method === "workflow.status") return route.fulfill({ json: { run, nodes: [] } });
    if (method === "workflow.script") {
      if (failRead) return route.fulfill({ status: 503, json: { code: "unavailable", message: "Script unavailable" } });
      return route.fulfill({ json: { script: source, state: run.state, version: run.version } });
    }
    assert.equal(method, "workflow.apply");
    if (refusal) return route.fulfill({ status: 409, json: { code: refusal, message: "The script was refused" } });
    run = { ...initial, version: run.version + 1 };
    source = body.script;
    return route.fulfill({ json: { run: run.run, version: run.version } });
  });
  const open = query => page.goto(`${server.resolvedUrls.local[0]}test/run-graph.html?live&${query}`);
  const button = name => page.getByRole("button", { name, exact: true });
  const edit = button("Edit script"), code = page.getByRole("textbox", { name: "Workflow JavaScript" });
  const apply = button("Apply changes"), restart = button("Apply & restart");
  await open(""); // Operate alone does not grant script access.
  await button("Stop").waitFor();
  assert.equal(await edit.count(), 0);
  await open("terminal&readonly");
  await edit.waitFor();
  assert.equal(await button("Stop").count(), 0);
  assert.deepEqual(requests("workflow.script"), []);
  assert.deepEqual(modules, []);
  failRead = true;
  await edit.click();
  await page.getByText("Script unavailable").waitFor();
  failRead = false;
  await button("Try again").click();
  await code.waitFor();
  assert.deepEqual(requests("workflow.script"), [{ run: run.run }, { run: run.run }]);
  assert.ok(await apply.isDisabled());
  assert.ok(modules.length > 0);
  assert.equal(await page.locator(".cm-lineNumbers").count(), 1);
  async function checkStyles() {
    assert.equal(await page.locator(".cm-scroller").evaluate(element => getComputedStyle(element).display), "flex");
    assert.ok(await code.evaluate(element => getComputedStyle(element.querySelector(".cm-line span")).color !== getComputedStyle(element).color));
  }
  await checkStyles();
  const zoom = await page.locator(".zoom").textContent();
  await code.press("Control+End");
  await page.keyboard.press("Enter");
  await page.keyboard.press("Tab");
  await page.keyboard.type("// 0 + 1");
  assert.ok((await code.textContent()).endsWith("  // 0 + 1"));
  assert.equal(await page.locator(".zoom").textContent(), zoom);
  await button("Undo").click();
  assert.ok(!(await code.textContent()).includes("0 + 1"));
  await button("Redo").click();
  const draft = await code.textContent();
  assert.ok(draft.endsWith("0 + 1"));
  await button("Find").click();
  await page.getByRole("textbox", { name: "Find" }).pressSequentially("trail");
  await page.locator(".cm-searchMatch").first().waitFor();
  await page.keyboard.press("Escape");
  await page.locator(".cm-search").waitFor({ state: "detached" });
  await page.keyboard.press("Escape");
  await button("Cancel").click();
  await page.goBack();
  await button("Cancel").click();
  assert.equal(await code.textContent(), draft);
  assert.ok(await page.evaluate(() => !window.dispatchEvent(new Event("beforeunload", { cancelable: true }))));
  refusal = "invalid";
  await apply.click();
  await page.getByText("The script was refused").waitFor();
  assert.equal(await code.textContent(), draft);
  assert.deepEqual(requests("workflow.apply"), [{ run: run.run, script: `${script}\n  // 0 + 1`, version: 3, restart: false }]);
  // A missed end event and an end in the stream both need a separate review before Restart can be pressed.
  run = { ...run, running: 0, state: phone ? "stopped" : "failed", result: "Old map", ended: at };
  if (phone) { refusal = "conflict"; await apply.click(); }
  else await changed();
  const review = button(phone ? "Refresh" : "Review restart");
  await review.waitFor();
  assert.equal(await restart.count(), 0);
  assert.ok(await apply.isDisabled());
  await review.click();
  await restart.waitFor();
  assert.equal(await code.textContent(), draft);
  assert.ok(requests("workflow.apply").every(request => request.restart === false));
  if (phone) await changed();
  await page.getByText("Old map").first().waitFor({ state: "attached" });
  refusal = undefined;
  await Promise.all([page.waitForResponse("**/v1/workflow.status"), restart.click()]);
  await code.waitFor({ state: "detached" });
  await page.getByText("Old map").first().waitFor({ state: "detached" });
  assert.deepEqual(requests("workflow.apply").at(-1), { ...requests("workflow.apply")[0], restart: true });
  assert.ok(await edit.evaluate(button => button === document.activeElement));
  // An unseen newer version must not overwrite or silently rebase the open draft.
  await edit.click();
  await code.press("Control+End");
  await page.keyboard.type(" + 2");
  source = "return 'another version'";
  run = { ...run, version: 5 };
  refusal = "stale";
  if (phone) await apply.click(); else await changed();
  await button("Open latest").click();
  await button("Cancel").click();
  assert.ok((await code.textContent()).endsWith("+ 2"));
  assert.ok(await apply.isDisabled());
  await button("Open latest").click();
  await button("Discard and open").click();
  await page.getByText("v5").waitFor();
  assert.equal(await code.textContent(), source);
  await checkStyles(); // Reopening on the same shadow root must keep CodeMirror’s rules.
  await code.press("Control+End");
  await page.keyboard.type(";");
  await button("Close").click();
  await button("Discard changes").click();
  await code.waitFor({ state: "detached" });
  // Syntax diagnostics are hints, not a gate. A live edit can apply without a restart.
  await edit.click();
  await code.press("Control+End");
  await page.keyboard.type(")");
  await page.locator(".cm-lintRange, .cm-lintPoint").first().waitFor();
  assert.ok(await apply.isEnabled());
  await code.press("Backspace");
  await page.keyboard.type(";");
  refusal = undefined;
  await Promise.all([page.waitForResponse("**/v1/workflow.status"), apply.click()]);
  await code.waitFor({ state: "detached" });
  assert.deepEqual(requests("workflow.apply").at(-1), { run: run.run, version: 5, restart: false, script: "return 'another version';" });
  // Another tab restarts a finished run and it ends before the first status response gets here.
  run = { ...run, state: "done", running: 0, ended: at, result: "First guide" };
  await changed();
  await page.getByText("First guide").waitFor();
  const held = Promise.withResolvers();
  const running = { ...initial, version: run.version + 1 };
  await page.route("**/v1/workflow.status", async route => {
    await held.promise;
    await route.fulfill({ json: { run: running, nodes: [] } });
  }, { times: 1 });
  run = running;
  await Promise.all([page.waitForRequest("**/v1/workflow.status"), changed()]);
  run = { ...running, state: "done", running: 0, ended: at, result: "Final guide" };
  await changed();
  held.resolve();
  await page.getByText("Final guide").waitFor();
  assert.deepEqual(errors, []);
  await page.close();
}
await browser.close();
await server.close();
await rm(outDir, { recursive: true });

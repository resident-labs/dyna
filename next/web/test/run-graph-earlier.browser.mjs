// Fixture browser test against Vite: node test/run-graph-earlier.browser.mjs PLAYWRIGHT_MODULE OUTPUT
// An inbox run with more items than the graph shows offers "Show earlier"; it stays readable and clickable at every zoom.
import assert from "node:assert/strict";
import { mkdir } from "node:fs/promises";
const { chromium } = await import(process.argv[2]);
const out = process.argv[3];
await mkdir(out, { recursive: true });
const browser = await chromium.launch({ executablePath: "/usr/bin/chromium", args: ["--no-sandbox"] });
for (const width of [1280, 390]) {
 const context = await browser.newContext({ viewport: { width, height: 800 }, hasTouch: width === 390, isMobile: width === 390 });
 const page = await context.newPage();
 const errors = [];
 page.on("pageerror", error => errors.push(String(error)));
 const at = "2026-11-13T09:00:00Z", usage = { model: "", inputTokens: 0, outputTokens: 0, cacheReadTokens: 0, cacheWriteTokens: 0 };
 const items = Array.from({ length: 40 }, (_, i) => ({ id: `item-${39 - i}`, name: "review", from: { kind: "owner" }, text: `PR ${39 - i}`, state: "done", created: at }));
 const nodes = items.flatMap((item, i) => ["Review", "Fix"].map((phase, j) => ({ run: "wf-inbox", key: `${item.id}-${phase}`, seq: 2 * (39 - i) + j, kind: "agent", label: `${phase} ${item.text}`, phase, lane: item.id, item: item.id, state: "done", toolCalls: 3, usage, started: at, ended: at })));
 const asked = [];
 await page.route("**/v1/**", route => {
  const method = new URL(route.request().url()).pathname.split("/").at(-1);
  let response = {};
  if (method === "workflow.status") {
   const shown = route.request().postDataJSON().items;
   asked.push(shown);
   response = { run: { run: "wf-inbox", room: "r", session: "s", name: "pr-review", profiles: ["sol"], inbox: true, version: 1, state: "idle", queued: 0, running: 0, done: 80, failed: 0, usage, started: at }, nodes, items };
  }
  return route.fulfill({ contentType: "application/json", body: JSON.stringify(response) });
 });
 await page.addInitScript(() => { window.EventSource = class extends EventTarget { constructor() { super(); window.events = this; } close() {} }; });
 const update = node => page.evaluate(event => window.events.onmessage({ data: JSON.stringify(event) }), { type: "workflow.node", body: { node }, seq: 0, at, id: "", from: { kind: "engine" } });
 await page.goto("http://localhost:5173/test/run-graph.html?live");
 const earlier = page.getByRole("button", { name: /^Show (earlier · 10 items|10 earlier)$/ });
 await earlier.waitFor();
 // Focus starts on the newest item. A retry at the other end needs focus, even without a layout change.
 const oldest = nodes.find(node => node.key === "item-10-Fix");
 const card = page.locator(`[data-key="${oldest.key}"]`);
 assert.ok((await card.boundingBox()).y < 0);
 const retry = { ...oldest, state: "running", started: "2026-11-13T09:10:00Z", ended: undefined };
 await update(retry);
 await page.locator(".edges path.live").waitFor({ state: "attached" });
 assert.ok((await card.boundingBox()).y > 0, "follow the running node");
 await update({ ...retry, state: "failed", ended: "2026-11-13T09:11:00Z" });
 await update({ ...retry, started: "2026-11-13T09:12:00Z", item: "item-0" });
 await card.waitFor({ state: "detached" }); // Same key, now outside the shown items.
 // Fit: 30 lanes of cards in 800 px is block zoom, where every card is a block.
 await page.keyboard.press("0");
 assert.ok(await page.locator(".layer.far").count(), "fitted, the graph is at block zoom");
 const transitioning = await page.locator(".node:not(:hover)").evaluateAll(cards => cards.filter(card => card.getAnimations().some(a => a instanceof CSSTransition)).length);
 assert.equal(transitioning, 0, "Fit does not animate the cards switching to blocks");
 await page.screenshot({ path: `${out}/${width}-far.png` });
 const box = await earlier.boundingBox();
 assert.ok(box && box.height >= 24 && box.width >= 100, `Show earlier is readable at block zoom: ${JSON.stringify(box)}`);
 assert.ok(box.x >= 0 && box.x + box.width <= width && box.y + box.height <= 800, `and on screen: ${JSON.stringify(box)}`);
 const size = await earlier.evaluate(element => { let scale = 1; for (let e = element; e; e = e.parentElement) { const t = getComputedStyle(e).transform; if (t && t !== "none") scale *= new DOMMatrix(t).a; } return parseFloat(getComputedStyle(element).fontSize) * scale; });
 assert.ok(size >= 12, `its text is at least 12 px on screen, not ${size}`);
 await earlier.click();
 await earlier.waitFor({ state: "detached" });
 assert.equal(asked.at(-1), 60, "Show earlier reads 30 more items");
 assert.deepEqual(errors, []);
 await context.close();
}
await browser.close();

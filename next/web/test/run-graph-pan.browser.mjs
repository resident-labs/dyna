// Fixture browser test against Vite: node test/run-graph-pan.browser.mjs PLAYWRIGHT_MODULE
import assert from "node:assert/strict";
const { chromium } = await import(process.argv[2]);
const browser = await chromium.launch({ executablePath: "/usr/bin/chromium", args: ["--no-sandbox"] });
const page = await browser.newPage({ viewport: { width: 800, height: 600 }, hasTouch: true });
const started = "2026-11-13T09:28:00Z", usage = {};
const run = { run: "wf-inbox", room: "r", session: "s", name: "Check", state: "running", running: 1, queued: 0, done: 0, failed: 0, usage, started };
const node = { run: run.run, key: "check", seq: 1, label: "Check", kind: "agent", state: "running", toolCalls: 1, usage, started };
await page.route("**/v1/workflow.status", route => route.fulfill({ json: { run, nodes: [node] } }));
await page.goto("http://localhost:5173/test/run-graph.html");
const card = page.locator(".node"), grid = page.locator(".grid"), viewport = page.locator(".viewport");
await card.waitFor();
await page.evaluate(() => document.fonts.ready);
const start = await card.boundingBox(), view = await viewport.boundingBox();
// The grid covers the viewport and its tiles line up with the graph origin, even at negative and fractional offsets.
async function checkGrid() {
 const box = await grid.boundingBox(), origin = await page.locator(".layer").boundingBox();
 const tile = await grid.evaluate(el => parseFloat(getComputedStyle(el).backgroundSize));
 for (const [axis, size] of [["x", "width"], ["y", "height"]]) {
  assert.ok(box[axis] <= view[axis] + 0.1 && box[axis] + box[size] >= view[axis] + view[size] - 0.1);
  const tiles = (origin[axis] - box[axis]) / tile;
  assert.ok(Math.abs(tiles - Math.round(tiles)) < 0.001);
 }
}
await checkGrid();
await page.mouse.move(start.x + 100, start.y + 30);
await page.mouse.down();
await page.mouse.move(start.x - 223, start.y - 171, { steps: 8 });
await page.mouse.up();
assert.equal(await page.locator(".drawer").count(), 0, "dragging a card does not open it");
const moved = await card.boundingBox();
assert.equal(moved.x, start.x - 323);
assert.equal(moved.y, start.y - 201);
await checkGrid();
// Zoom about a point on the card, not the origin of the repeating grid.
const x = Math.round(moved.x + 80), y = Math.round(moved.y + 20);
await page.mouse.move(x, y);
await page.mouse.wheel(0, -110);
await page.getByText("118%", { exact: true }).waitFor();
const zoomed = await card.boundingBox();
assert.ok(Math.abs(zoomed.x + (x - moved.x) * zoomed.width / moved.width - x) < 0.1);
assert.ok(Math.abs(zoomed.y + (y - moved.y) * zoomed.height / moved.height - y) < 0.1);
await checkGrid();
await page.keyboard.press("0");
assert.deepEqual(await card.boundingBox(), start);
// Touch drags and pinches may finish with no click. The next activation belongs to the new input.
const cdp = await page.context().newCDPSession(page);
const touch = (type, ...xs) => cdp.send("Input.dispatchTouchEvent", { type, touchPoints: xs.map((x, id) => ({ x, y: 330, id })) });
await touch("touchStart", 400);
await touch("touchMove", 450);
await touch("touchEnd");
assert.equal((await card.boundingBox()).x, start.x + 50);
assert.equal(await page.locator(".drawer").count(), 0);
await page.getByRole("button", { name: "Fit" }).press("Enter");
assert.deepEqual(await card.boundingBox(), start, "the first keyboard activation after dragging works");
await touch("touchStart", 350, 450);
await touch("touchMove", 325, 475);
await touch("touchEnd");
assert.equal(await page.locator(".zoom").innerText(), "150%");
await page.getByRole("button", { name: "Zoom out" }).tap();
assert.equal(await page.locator(".zoom").innerText(), "120%", "the first tap after pinching works");
await page.keyboard.press("0");
// Keyboard focus can scroll the viewport to reveal a card. The background must still reach its bottom edge.
for (let i = 0; i < 5; i++) await page.keyboard.press("ArrowUp");
await page.getByRole("button", { name: "Zoom out" }).focus();
await page.keyboard.press("Shift+Tab");
assert.ok(await card.evaluate(el => el === document.activeElement));
const background = await grid.boundingBox();
assert.ok(background.y + background.height >= view.y + view.height - 0.1);
await browser.close();

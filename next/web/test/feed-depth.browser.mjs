// Build first, then: node test/feed-depth.browser.mjs /path/to/playwright/index.mjs [evidence-directory]
// Exercises the real built App with deterministic API fixtures, not a hand-built control mock.
import assert from "node:assert/strict";
import http from "node:http";
import { mkdir, readFile } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";
const { chromium } = await import(process.argv[2]);
const output = process.argv[3] ?? "/box/shared/design/built/feed-depth";
await mkdir(output, { recursive: true });
const dist = fileURLToPath(new URL("../dist/", import.meta.url));
const at = "2026-11-06T10:00:00Z";
const owner = { kind: "owner" };
const principal = session => ({ kind: "session", session });
function sessions(room) {
  return [["root", ""], ["build-lead", "root"], ["review-lead", "root"], ["builder", "build-lead"], ["deep-builder", "builder"]].map(([name, parent]) => ({
    id: `${room}-${name}`, name, parent: parent && `${room}-${parent}`, profile: "sol", box: `box-${room}-${name}`, boxState: "ready", computer: "stopped", goal: "", lastRead: 100, hadJobs: false, startedAt: at,
  }));
}
function events(room) {
  const p = name => principal(`${room}-${name}`);
  const posts = [
    [owner, [p("root")], "Please keep the room feed easy to follow."],
    [p("root"), [p("deep-builder")], "Keep going with the browser checks."],
    [p("build-lead"), [p("review-lead")], "The change is ready for independent review."],
    [p("builder"), [p("build-lead")], "The focused tests are passing."],
    [p("deep-builder"), [p("builder")], "I checked the remaining edge cases."],
    [p("deep-builder"), [owner], "The screenshot and persistence checks are ready."],
    [principal("closed-session"), [p("deep-builder")], "Historical update from a closed session."],
    [principal("room-b-root"), [p("build-lead")], "Update from the other room's root."],
  ].map(([from, mentions, text], i) => ({ seq: i + 1, id: `${room}-post-${i + 1}`, at, room, type: "post.created", from, body: { home: { kind: "feed" }, text, mentions } }));
  return [...posts, { seq: 9, id: `${room}-start`, at, room, type: "turn.started", from: { kind: "engine" }, body: { session: `${room}-deep-builder`, turn: "turn", inputs: [] } },
    { seq: 10, id: `${room}-end`, at: "2026-11-06T10:06:00Z", room, type: "turn.ended", from: { kind: "engine" }, body: { session: `${room}-deep-builder`, turn: "turn", outcome: "stopped", usage: { model: "m", inputTokens: 0, outputTokens: 0, cacheReadTokens: 0, cacheWriteTokens: 0 } } }];
}
// Room C has DMs and work comments for the "Include commentary" switch.
const say = (seq, from, home, text, mentions) => ({ seq, id: `c-${seq}`, at: `2026-11-06T10:0${seq}:00Z`, room: "room-c", type: "post.created", from, body: { home, text, mentions } });
const talk = [
  say(1, owner, { kind: "feed" }, "Can you check why the upload is slow?", [principal("room-c-root")]),
  say(3, owner, { kind: "dm", session: "room-c-build-lead" }, "Did the tests pass on the phone?"),
  say(4, principal("room-c-build-lead"), { kind: "dm", session: "room-c-build-lead" }, "Yes, all of them passed."),
  say(6, principal("room-c-root"), { kind: "feed" }, "The upload is fast again.", [owner]),
];
const comments = [["root", 1, "I'll compare the upload with and without the cache."], ["deep-builder", 2, "Reading the cache settings."], ["root", 4, "The cache was off. I'm turning it back on."]]
  .map(([name, seq, text], i) => ({ id: `comment-${i}`, session: `room-c-${name}`, turn: "t", seq, at: `2026-11-06T10:0${seq}:30Z`, text }));
const streams = new Set();
const rooms = ["room-a", "room-b", "room-c"].map((id, i) => ({ id, name: ["dyna", "horizon", "upload"][i], paused: false, created: at, lastRead: 100, waiting: [], questions: [], working: [], failed: 0, hostless: 0 }));
function answer(method, request) {
  switch (method) {
    case "room.list": return { rooms, seq: 10 };
    case "device.scopes": return { scopes: ["read", "operate", "admin"] };
    case "session.list": return { sessions: sessions(request.room ?? "room-a"), seq: 10 };
    case "events.list": return { events: (request.room === "room-c" ? talk : events(request.room)).filter(event => request.beforeSeq ? event.seq < request.beforeSeq : event.seq > request.afterSeq), names: { "closed-session": "closed-builder", "room-b-root": "horizon:root" } };
    case "transcript.commentary": return { items: request.room === "room-c" ? comments.filter(({ seq }) => seq >= request.fromSeq) : [] };
    case "workflow.list": return { runs: [] };
    case "op.list": return { operations: [] };
    case "question.list": return { questions: [] };
    case "goal.list": return { goals: [] };
    case "pr.list": return { prs: [] };
    case "host.list": return { hosts: [] };
    case "accounts.list": return { accounts: [{ id: "a", provider: "openai", state: "connected", label: "a" }] };
    case "accounts.quota": return { accounts: [] };
    default: return {};
  }
}
const server = http.createServer(async (request, response) => {
  const url = new URL(request.url, "http://fixture");
  if (url.pathname === "/v1/events") {
    response.writeHead(200, { "Content-Type": "text/event-stream" });
    response.write('event: hello\ndata: {"build":"feed-depth-fixture"}\n\n');
    streams.add(response); response.on("close", () => streams.delete(response));
    return;
  }
  if (url.pathname.startsWith("/v1/")) {
    let data = "";
    for await (const chunk of request) data += chunk;
    response.writeHead(200, { "Content-Type": "application/json" });
    response.end(JSON.stringify(answer(url.pathname.slice(4), JSON.parse(data || "{}"))));
    return;
  }
  const relative = url.pathname.slice(1);
  const file = relative.startsWith("assets/") ? path.join(dist, relative) : path.join(dist, "index.html");
  const mime = { ".js": "text/javascript", ".css": "text/css", ".html": "text/html", ".woff2": "font/woff2" }[path.extname(file)] ?? "application/octet-stream";
  response.writeHead(200, { "Content-Type": mime });
  response.end(await readFile(file));
});
await new Promise(resolve => server.listen(0, "127.0.0.1", resolve));
const base = `http://127.0.0.1:${server.address().port}`;
const browser = await chromium.launch({ executablePath: "/usr/bin/chromium", args: ["--no-sandbox"] });
try {
  const context = await browser.newContext({ viewport: { width: 1280, height: 1000 } });
  const page = await context.newPage();
  const errors = [];
  page.on("pageerror", error => errors.push(String(error)));
  const select = page.getByRole("button", { name: /^Show: / });
  const label = async () => (await select.getAttribute("aria-label")).replace("Show: ", "").replace(", with commentary", "");
  const pick = async name => { await select.click(); await page.getByRole("menuitemradio", { name }).click(); };
  const count = async expected => {
    await page.waitForFunction(expected => document.querySelectorAll("article.post").length === expected, expected);
    assert.ok((await page.getByText("deep-builder worked for 6 min", { exact: false }).count()) > 0, "activity always visible");
  };
  await page.goto(`${base}/r/room-a`);
  await select.waitFor();
  assert.equal(await label(), "All", "All is the default");
  await count(8);
  await pick(/^Council/); await count(3);
  assert.equal(await page.getByText("The change is ready for independent review.", { exact: true }).count(), 0, "lead to lead hidden in Root");
  assert.equal(await page.getByText("Historical update from a closed session.", { exact: true }).count(), 0, "unknown post is not a Root exemption");
  assert.equal(await page.evaluate(() => localStorage.getItem("dyna.feed-depth:room-a")), "root");
  await page.reload(); await select.waitFor(); assert.equal(await label(), "Council"); await count(3);
  await page.locator('nav[aria-label="Rooms"] a[href="/r/room-b"]').click();
  await page.waitForURL("**/r/room-b"); assert.equal(await label(), "All", "new room defaults independently"); await count(8);
  await pick(/^Leads/); await count(6);
  await page.reload(); await select.waitFor(); assert.equal(await label(), "Leads"); await count(6);
  await page.locator('nav[aria-label="Rooms"] a[href="/r/room-a"]').click();
  await page.waitForURL("**/r/room-a"); assert.equal(await label(), "Council"); await count(3);
  await select.focus(); await page.keyboard.press("ArrowDown"); await page.getByRole("menu").waitFor(); await page.keyboard.press("Home"); await page.keyboard.press("ArrowDown"); await page.keyboard.press("Enter");
  assert.equal(await label(), "Leads", "the menu works from the keyboard"); await count(6);
  assert.equal(await page.getByText("The change is ready for independent review.", { exact: true }).count(), 1);
  assert.equal(await page.getByText("The focused tests are passing.", { exact: true }).count(), 0, "depth 2 builder to depth 1 build-lead hidden in Leads");
  assert.equal(await page.getByText("I checked the remaining edge cases.", { exact: true }).count(), 0, "known deep-to-worker hidden in Leads");
  assert.equal(await page.getByText("Historical update from a closed session.", { exact: true }).count(), 1, "unknown plus known deep fails open");
  assert.equal(await page.getByText("Keep going with the browser checks.", { exact: true }).count(), 1, "root to deep stays visible");
  assert.equal(await page.getByText("The screenshot and persistence checks are ready.", { exact: true }).count(), 1, "deep to owner stays visible");
  await page.evaluate(() => document.fonts.ready);
  // One representative screenshot is attached to the PR; the remaining sizes/themes are preserved as evidence.
  for (const theme of ["carbon", "light"]) for (const width of [1280, 390]) {
    await page.evaluate(theme => { localStorage.setItem("dyna.theme", theme); }, theme);
    await page.setViewportSize({ width, height: 1000 }); await page.reload(); await select.waitFor(); await count(6);
    await page.evaluate(() => document.fonts.ready);
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), "no horizontal overflow");
    assert.ok(await page.locator("main > header .heading strong").evaluate(node => node.clientWidth >= node.scrollWidth), "short room title remains readable beside filter");
    await page.screenshot({ path: `${output}/feed-depth-${theme === "carbon" ? "dark" : theme}-${width}.png`, fullPage: true });
  }
  await page.evaluate(() => localStorage.setItem("dyna.feed-depth:room-a", "invalid"));
  await page.reload(); await select.waitFor(); assert.equal(await label(), "All");
  await page.evaluate(() => localStorage.setItem("dyna.theme", "carbon"));
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.goto(`${base}/r/room-c`);
  const include = page.getByRole("button", { name: "Include commentary" });
  const shows = expected => page.waitForFunction(expected => document.querySelectorAll("article.post").length === expected, expected);
  await include.waitFor(); assert.equal(await include.getAttribute("aria-pressed"), "false"); await shows(2);
  await page.screenshot({ path: `${output}/commentary-off-dark-1280.png` });
  await include.click(); await shows(7);
  await pick(/^Council/); await shows(6);
  assert.equal(await page.getByText("Reading the cache settings.").count(), 0, "a helper's comment stays out of Council");
  await page.reload(); await include.waitFor(); assert.equal(await include.getAttribute("aria-pressed"), "true"); await shows(6);
  comments.push({ ...comments[2], id: "comment-live", seq: 6, at: "2026-11-06T10:07:00Z", text: "Now I'm watching the next upload." });
  for (const stream of streams) stream.write(`data: ${JSON.stringify({ seq: 0, id: "live", at, room: "room-c", from: principal("room-c-root"), type: "transcript.changed", body: { session: "room-c-root", turn: "t" } })}\n\n`);
  await shows(7);
  for (const theme of ["carbon", "light"]) for (const width of [1280, 390]) {
    await page.evaluate(theme => { localStorage.setItem("dyna.theme", theme); }, theme);
    await page.setViewportSize({ width, height: 800 }); await page.reload(); await shows(7);
    await page.evaluate(() => document.fonts.ready);
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), "no horizontal overflow");
    await page.screenshot({ path: `${output}/commentary-on-${theme === "carbon" ? "dark" : theme}-${width}.png` });
  }
  await page.setViewportSize({ width: 320, height: 800 }); await page.reload(); await shows(7);
  assert.ok(await page.locator("main > header .heading strong").evaluate(node => node.clientWidth >= 40), "a short room name still fits at 320 px");
  const whole = await page.getByText("in your DM with build-lead").evaluate(node => node.scrollWidth <= node.clientWidth && node.getBoundingClientRect().right <= innerWidth);
  assert.ok(whole, "the DM's agent reads whole at 320 px");
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), "no horizontal overflow at 320 px");
  await page.screenshot({ path: `${output}/commentary-on-light-320.png` });
  const tablet = await browser.newContext({ viewport: { width: 1024, height: 768 }, hasTouch: true, isMobile: true });
  const touch = await tablet.newPage();
  await touch.goto(`${base}/r/room-c`);
  const target = touch.getByRole("button", { name: "Include commentary" });
  await target.waitFor();
  assert.ok(await touch.evaluate(() => matchMedia("(hover: none)").matches), "the tablet has no hover");
  const box = await target.boundingBox();
  assert.ok(box.height >= 40 && box.width >= 40, "a finger-sized switch on a touch tablet");
  await target.tap(); assert.equal(await target.getAttribute("aria-pressed"), "true");
  await touch.screenshot({ path: `${output}/commentary-on-tablet-1024.png` });
  await tablet.close();
  await select.click(); await page.screenshot({ path: `${output}/show-menu-light-320.png` });
  await page.getByRole("menuitemcheckbox", { name: /^Include commentary/ }).click(); await shows(2);
  assert.deepEqual(errors, []);
  console.log("PASS: real App default All, exact Root/Leads/unknown predicates, activity, room switch, reload persistence, keyboard and four theme/viewport screenshots.");
  await context.close();
} finally {
  await browser.close();
  server.closeAllConnections(); await new Promise(resolve => server.close(resolve));
}

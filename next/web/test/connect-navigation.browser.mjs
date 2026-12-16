// From next/web: node test/connect-navigation.browser.mjs /path/to/playwright/index.mjs
// Exercise the real App, composer and Connect watcher. No external route is contacted.
import assert from "node:assert/strict";
import { createServer } from "vite";
const { chromium } = await import(process.argv[2]);
const server = await createServer({ server: { host: "127.0.0.1", port: 0, hmr: false } });
await server.listen();
const browser = await chromium.launch({ executablePath: "/usr/bin/chromium", args: ["--no-sandbox"] });
try {
  const page = await browser.newPage();
  const errors = [];
  page.on("pageerror", error => errors.push(error.message));
  await page.addInitScript(() => {
    localStorage.setItem("dyna.draft:room/", "restored draft");
    window.EventSource = class extends EventTarget {
      constructor(url) { super(); if (!url.includes("room=")) window.owner = this; }
      close() {}
    };
    const at = new Date().toISOString();
    const fixtures = {
      "room.list": { seq: 0, rooms: [{ id: "room", name: "Room", created: at, waiting: [], working: [] }] },
      "device.scopes": { scopes: ["read", "operate"] },
      "session.list": { seq: 0, sessions: [{ id: "root", name: "root", startedAt: at, profile: "test", boxState: "ready" }] },
      "profile.list": { profiles: [{ profile: { name: "test", model: "test", taste: 7, intelligence: 7, cost: 7 } }] },
      "events.list": { events: [] }, "workflow.list": { runs: [] }, "op.list": { operations: [] },
      "question.list": { questions: [] }, "goal.list": { goals: [] }, "pr.list": { prs: [] },
    };
    window.posts = [];
    window.probes = 0;
    window.fetch = async (url, options) => {
      if (url === "/api/connect/routes") {
        const { putPin } = await import("/src/lib/connect.ts");
        await putPin({ machine: "test", key: "AQ", relay: "https://relay.example", at: 1 });
        return Response.json({ machine: "test", current: location.origin, routes: [location.origin, "https://other.example"],
          expires: new Date(Date.now() + 3_600_000).toISOString() });
      }
      if (url.startsWith("https://other.example/connect/v1/hello?")) {
        window.probes++;
        return new Response(null, { status: 404 });
      }
      if (url === "/v1/post") return new Promise(resolve => {
        window.posts.push({ request: JSON.parse(options.body), finish: () => resolve(Response.json({ seq: 10 })),
          fail: () => resolve(Response.json({ code: "unavailable", message: "offline" }, { status: 503 })) });
      });
      if (url === "/v1/session.set_profile") return new Promise(resolve => { window.switched = () => resolve(Response.json({})); });
      return Response.json(fixtures[url.slice(4)] ?? {});
    };
  });
  const input = page.getByRole("combobox", { name: "Message", exact: true });
  const send = page.getByRole("button", { name: "Send", exact: true });
  const navigate = async path => {
    await page.evaluate(path => { history.pushState({}, "", path); window.dispatchEvent(new PopStateEvent("popstate")); }, path);
    await input.waitFor();
  };
  await page.goto(server.resolvedUrls.local[0] + "r/room");
  await input.waitFor();
  assert.equal(await input.inputValue(), "restored draft");
  await page.evaluate(() => {
    window.owner.onerror();
    const now = Date.now();
    Date.now = () => now + 21_000;
    window.canProbe = () => {
      const before = window.probes;
      window.dispatchEvent(new Event("online"));
      return window.probes > before;
    };
  });
  assert.equal(await page.evaluate(() => window.canProbe()), false);
  await input.fill("");
  await page.waitForFunction(() => window.canProbe());

  // Keep both deliveries pending, then settle only one. A boolean would let the other post disappear.
  await input.fill("feed"); await send.click();
  await page.waitForFunction(() => window.posts.length === 1);
  assert.equal(await page.evaluate(() => window.canProbe()), false);
  await navigate("/r/room/s/root");
  await input.fill("open DM"); await send.click();
  await page.waitForFunction(() => window.posts.length === 2);
  await page.evaluate(() => window.posts[0].finish());
  assert.equal(await page.evaluate(() => window.canProbe()), false);
  await page.evaluate(() => window.posts[1].finish());
  await page.waitForFunction(() => window.canProbe());

  // A delayed command whose DM is no longer open uses the direct post path.
  await input.fill("!test outgoing DM"); await send.click();
  await page.waitForFunction(() => window.switched !== undefined);
  await navigate("/r/room");
  await page.evaluate(() => window.switched());
  await page.waitForFunction(() => window.posts.length === 3);
  assert.deepEqual(await page.evaluate(() => window.posts.map(({ request }) => [request.text, request.home?.session])),
    [["feed", undefined], ["open DM", "root"], ["outgoing DM", "root"]]);
  assert.equal(await page.evaluate(() => window.canProbe()), false);
  await page.evaluate(() => window.posts[2].finish());
  await page.waitForFunction(() => window.canProbe());

  // Retry removes the failed row from unsent before the replacement request settles.
  await input.fill("retry me"); await send.click();
  await page.waitForFunction(() => window.posts.length === 4);
  await page.evaluate(() => window.posts[3].fail());
  const retry = page.getByRole("button", { name: "Retry", exact: true });
  await retry.waitFor();
  assert.equal(await page.evaluate(() => window.canProbe()), false);
  await retry.click();
  await page.waitForFunction(() => window.posts.length === 5);
  assert.equal(await page.evaluate(() => window.canProbe()), false, "Retry still has a post in flight");
  await page.evaluate(() => window.posts[4].finish());
  await page.waitForFunction(() => window.canProbe());
  assert.deepEqual(errors, []);
  console.log("PASS: clearing a restored draft releases Connect, feed and DM posts including Retry block it through settlement");
} finally { await browser.close(); await server.close(); }

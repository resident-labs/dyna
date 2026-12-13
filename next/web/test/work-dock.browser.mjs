// npm run build, then node test/work-dock.browser.mjs /path/to/playwright-core/index.mjs [screenshots]
// No engine: serve the built App and synthetic events, API responses and terminal sockets in Chromium.
import assert from "node:assert/strict";
import { mkdir } from "node:fs/promises";
import { fileURLToPath } from "node:url";
const { chromium } = await import(process.argv[2]);
const out = process.argv[3];
if (out) await mkdir(out, { recursive: true });
const dist = fileURLToPath(new URL("../dist/", import.meta.url));
const browser = await chromium.launch({ executablePath: "/usr/bin/chromium", args: ["--no-sandbox"] });
const ago = minutes => new Date(Date.now() - minutes * 60000).toISOString();
const at = ago(20), room = "studio", session = "root", dm = `/r/${room}/s/${session}`;
const usage = { model: "", inputTokens: 0, outputTokens: 0, cacheReadTokens: 0, cacheWriteTokens: 0 };
const sessions = ["root", "reviewer", "docs"].map((id, i) => ({ id, name: id, parent: i ? session : "", profile: "opus", box: `box-${id}`, boxState: "ready", shellJobs: id === "docs" ? 0 : 1, startedAt: at }));
const run = (name, state, minutes, owner = session) => ({ room, session: owner, run: name, name, state, usage, version: 1, profiles: [],
  started: ago(minutes + 4), ...(["running", "idle"].includes(state) ? {} : { ended: ago(minutes) }), inbox: state === "idle", done: 4, queued: 0, failed: 0, running: state === "running" ? 2 : 0 });
const active = [run("build-preview", "running", 1), run("review-copy", "running", 3), run("watch-inbox", "idle", 0), run("link-check", "running", 4, "reviewer")];
const ended = ["index-pages", "check-layout", "sync-images", "collect-notes", "preview-cards", "create-icons", "copy-edit", "audit-fonts", "check-redirects", "fetch-assets", "publish-docs"]
  .map((name, i) => run(name, ["done", "stopped", "failed"][i % 3], i * 6 + 4));
const feedOnly = run("style-review", "failed", 2, "reviewer"), dmOnly = run("archive", "done", 2000);
const owner = { kind: "owner" }, root = { kind: "session", session };
const prompt = "Can you check the new landing page on mobile before we publish?";
const answer = "The layout fits at 320 and 390 pixels. I’m building a preview and checking the copy now.";
const events = [prompt, answer].map((text, i) => ({ seq: i + 1, id: `post-${i}`, at, room, type: "post.created", from: i ? root : owner, body: { text, home: { kind: "feed" }, mentions: [i ? owner : root] } }));
const turns = [{ id: "t", started: at, ended: ago(18), durationMs: 120000, outcome: "completed", inputs: [{ ...events[0], text: prompt, home: { kind: "dm", session } }], items: [{ id: "reply", turn: "t", kind: "text", at, text: answer }] }];
try {
  for (const width of [1440, 390, 320]) {
    const page = await browser.newPage({ viewport: { width, height: width === 1440 ? 900 : 844 }, hasTouch: width < 600 });
    page.setDefaultTimeout(5000);
    const errors = [], reads = [];
    page.on("pageerror", e => errors.push(String(e)));
    await page.addInitScript(at => {
      if (!localStorage.getItem("dyna.theme")) localStorage.setItem("dyna.theme", "carbon");
      window.WebSocket = class { constructor(url) { window.sockets.push(url.searchParams.get("box")); } send() {} close() {} };
      window.sockets = [];
      window.EventSource = class extends EventTarget {
        constructor(url) {
          super();
          if (url.startsWith("/v1/shell/watch")) queueMicrotask(() => this.onmessage({ data: JSON.stringify({ job: "j", description: "Build CSS", command: "npm run build", running: true, exitCode: 0, started: at, text: "Building styles" }) }));
          else { window.stream = this; queueMicrotask(() => this.dispatchEvent(new MessageEvent("hello", { data: JSON.stringify({ build: "dock", roomUnion: true }) }))); }
        }
        close() {}
      };
    }, at);
    let runs = [...active, ...ended, feedOnly], terminal = true, fail = false, hold, hosts = [];
    await page.route("**/*", async route => {
      const req = route.request(), path = new URL(req.url()).pathname;
      if (!path.startsWith("/v1/")) return route.fulfill({ path: dist + (path.startsWith("/assets/") ? path.slice(1) : "index.html") });
      const method = path.slice(4), request = req.postDataJSON();
      if (method === "workflow.list") {
        reads.push(request);
        const rows = request.session ? [...runs, dmOnly].filter(r => r.session === request.session) : runs;
        if (hold) await hold;
        return fail ? route.fulfill({ status: 500, json: { code: "failed", message: "Failed" } }) : route.fulfill({ json: { runs: rows } });
      }
      const json = {
        "room.list": { rooms: [{ id: room, name: room, created: at, lastRead: 10, waiting: [], questions: [], working: [] }], seq: 10 },
        "session.list": { sessions, seq: 10 }, "device.scopes": { scopes: terminal ? ["read", "operate", "terminal"] : ["read"] },
        "host.list": { hosts }, "events.list": { events, names: {} }, "transcript.read": { turns, steps: [] },
        "workflow.status": { run: [...runs, dmOnly].find(r => r.run === request?.run), nodes: [] },
      }[method];
      return route.fulfill({ json: json ?? {} });
    });
    const shot = async name => {
      await page.evaluate(() => document.fonts.ready);
      if (out) await page.screenshot({ path: `${out}/${name}-${width}.png`, animations: "disabled" });
    };
    const visit = async path => {
      await page.goto(`http://localhost${path}`);
      await page.getByText(answer, { exact: false }).first().waitFor();
      await bar.getByText("Loading workflows…").waitFor({ state: "hidden" });
    };
    const bar = page.getByRole("region", { name: "Work", exact: true });
    const action = name => bar.getByRole("button", { name, exact: true });
    const history = action("Workflow history"), picker = action("New terminal"), direct = action("Terminal");
    const dialog = page.getByRole("dialog"), jobs = action("Jobs, 1 running");
    const focus = target => target.evaluate(node => node === document.activeElement);
    const escape = async trigger => {
      await page.keyboard.press("Escape");
      await dialog.waitFor({ state: "hidden" });
      await page.locator("dialog.modal").waitFor({ state: "detached" });
      assert.ok(await focus(trigger), `focus back on ${await trigger.getAttribute("aria-label")}`);
    };
    const emit = run => page.evaluate(event => window.stream.onmessage({ data: JSON.stringify(event) }), {
      type: "workflow.changed", room, seq: 0, at, id: "", from: { kind: "engine" }, body: { run },
    });
    const fits = async () => assert.ok(await bar.evaluate(node => node.scrollWidth <= node.clientWidth && node.getBoundingClientRect().bottom <= innerHeight &&
      [...node.querySelectorAll("button, a")].every(child => child.getBoundingClientRect().right <= node.getBoundingClientRect().right)));
    const phone = width < 640;
    const keyboard = height => page.evaluate(value => {
      Object.defineProperty(visualViewport, "height", { configurable: true, value });
      visualViewport.dispatchEvent(new Event("resize"));
    }, height);
    await visit(dm);
    await jobs.waitFor();
    await fits();
    await shot("after-dm");
    assert.deepEqual(reads, [{ room }], "no DM history read before opening");
    const links = bar.getByRole("navigation").getByRole("link");
    assert.match(await links.first().getAttribute("aria-label"), /build-preview, Running, 4\/6/);
    assert.equal(await bar.getByText("index-pages").count(), 0);
    if (phone) {
      await page.locator(".composer textarea").focus();
      await keyboard(426);
      assert.equal(await bar.evaluate(node => node.getBoundingClientRect().bottom), 426);
      await keyboard(844);
      const more = action("2 more active workflows");
      await more.press("Enter");
      await dialog.getByText("Listening").waitFor();
      assert.equal(await dialog.getByRole("link").count(), 3);
      assert.ok(await focus(dialog.getByRole("link").first()));
      await shot("active");
      await escape(more);
    } else {
      assert.match(await links.last().innerText(), /Listening/);
      assert.match(await links.first().innerText(), /5m/);
    }
    await history.click();
    await dialog.getByText("archive").waitFor();
    assert.deepEqual(reads.at(-1), { room, session });
    assert.equal(await dialog.getByText("style-review").count(), 0);
    assert.equal(await dialog.getByText("build-preview").count(), 0);
    assert.equal(await dialog.locator("a:focus-visible").count(), 0, "no keyboard ring on pointer open");
    await shot("history-dm");
    await escape(history);
    // Start another read, then finish a run before its old snapshot arrives. Continue it while history is open.
    let release;
    hold = new Promise(resolve => release = resolve);
    await history.click();
    await dialog.getByText("Loading history…").waitFor();
    await emit({ ...active[1], done: 7 });
    await emit({ ...active[0], state: "stopped", ended: ago(0), running: 0 });
    release(); hold = undefined;
    await dialog.getByText("Loading history…").waitFor({ state: "hidden" });
    assert.match(await dialog.getByRole("link").first().innerText(), /build-preview.*Stopped/s);
    assert.match(await links.first().innerText(), /review-copy.*7\/9/s, "a late list must not roll back live progress");
    await emit({ ...active[0], version: 2 });
    await dialog.getByText("build-preview").waitFor({ state: "detached" });
    const archived = dialog.getByRole("link").filter({ hasText: "archive" });
    assert.equal(await archived.getAttribute("href"), `/r/${room}/w/archive`);
    await archived.click();
    await page.getByRole("dialog", { name: "Workflow archive" }).waitFor();
    await dialog.getByRole("button", { name: "Back", exact: true }).click();
    await page.waitForURL(`**${dm}`);
    fail = true;
    await history.click();
    const retry = dialog.getByText("Try again");
    await retry.waitFor();
    fail = false;
    await retry.click();
    await retry.waitFor({ state: "hidden" });
    await escape(history);
    await jobs.click();
    await dialog.getByText("Build CSS").waitFor();
    await shot("jobs");
    await escape(jobs);
    await jobs.click();
    await dialog.getByText("Build CSS").click();
    await page.getByText("Building styles", { exact: false }).waitFor();
    await shot("output");
    if (!phone) {
      const pane = page.getByRole("region", { name: "Terminals" });
      const height = () => pane.locator(".tabpanel:visible").evaluate(node => node.clientHeight);
      const start = await height(), grip = page.getByRole("separator", { name: "Terminal height" });
      await grip.press("ArrowUp");
      const raised = await height();
      await pane.getByRole("button", { name: "Maximize the terminals" }).click();
      const maximized = await height();
      assert.equal(raised, start + 24, "ArrowUp grows the output");
      assert.ok(maximized > raised, "Maximize grows the output again");
      await fits();
      await shot("maximized");
      await pane.getByRole("button", { name: "Restore the terminals" }).click();
      assert.equal(await height(), raised, "Restore keeps the chosen height");
      const edge = await grip.boundingBox();
      await page.mouse.move(edge.x + 24, edge.y + 3);
      await page.mouse.down();
      await page.mouse.move(edge.x + 24, edge.y - 45);
      await page.mouse.up();
      assert.equal(await height(), raised + 48, "dragging up grows the output");
      console.log(`Output: ${start} → ArrowUp ${raised} → Maximize ${maximized} → Restore ${raised} → drag ${await height()} px`);
    }
    if (phone) {
      await page.keyboard.press("Escape");
      await dialog.getByText("Build CSS").waitFor();
      await escape(jobs);
    }
    hosts = [{ name: "studio-host" }];
    await picker.press("Enter");
    await page.keyboard.press("ArrowDown");
    assert.ok(await focus(page.getByRole("menuitem", { name: "reviewer" })));
    await page.getByRole("menuitem", { name: "studio-host" }).waitFor();
    await shot("picker");
    await escape(picker);
    hosts = [];
    await direct.click();
    await page.waitForFunction(() => window.sockets.includes("root"));
    if (phone) {
      const keys = page.getByRole("toolbar", { name: "Terminal keys" });
      await keys.waitFor();
      await keyboard(426);
      assert.ok(await keys.evaluate(node => node.getBoundingClientRect().bottom <= 426));
      await keyboard(844);
      await page.getByRole("button", { name: "Back", exact: true }).click();
    } else {
      await page.getByRole("button", { name: "Float the terminals" }).click();
      await page.getByRole("button", { name: "Collapse the terminals" }).click();
      await fits();
      await shot("floating");
      await direct.click();
      await page.getByRole("button", { name: "Dock the terminals" }).click();
      assert.equal(await page.getByRole("tab", { name: "root shell" }).count(), 1);
      await page.getByRole("button", { name: "Collapse the terminals" }).click();
    }
    const previousThread = await page.locator("main .thread-frame > .thread").elementHandle();
    await page.locator("main > header a:visible").first().click();
    await action("Jobs, 2 running").waitFor();
    // A scroll queued before navigation can still reach the detached thread.
    await previousThread.evaluate(node => node.dispatchEvent(new Event("scroll")));
    await previousThread.dispose();
    assert.equal(await direct.count(), 0);
    await page.getByRole("tab", { name: "root shell" }).waitFor();
    if (!phone) await page.getByRole("tab", { name: "Build CSS" }).waitFor();
    await picker.click();
    await page.getByRole("menuitem", { name: "reviewer" }).click();
    await page.waitForFunction(() => window.sockets.includes("reviewer"));
    assert.deepEqual(await page.evaluate(() => window.sockets), ["root", "reviewer"]);

    // The feed's first subscribed list is still at 4/6. A later History request needs its own
    // snapshot, not the in-flight response from before a 7/9 progress event.
    hold = new Promise(resolve => release = resolve);
    const started = page.waitForRequest("**/v1/workflow.list");
    const opening = visit(`/r/${room}`);
    await started;
    await bar.getByText("Loading workflows…").waitFor();
    const advanced = { ...active[0], done: 7 };
    await emit(advanced);
    await opening;
    runs = [advanced, ...runs.slice(1)];
    hold = undefined;
    await history.click();
    await dialog.getByText("style-review").waitFor();
    const slow = page.waitForResponse("**/v1/workflow.list");
    release();
    await (await slow).finished();
    await escape(history);
    assert.match(await links.first().innerText(), /7\/9/);
    runs = [...active, ...ended, feedOnly];
    await visit(`/r/${room}`);
    await fits();
    await shot("after-feed");
    if (!phone) {
      await page.getByRole("button", { name: "2 idle sessions" }).click();
      await page.locator(".member[href$=\"/s/reviewer\"]").hover();
      await page.getByRole("button", { name: "reviewer's background jobs, 1 running" }).click();
      await dialog.getByText("Build CSS").waitFor();
      assert.equal(await dialog.locator("select").inputValue(), "reviewer");
      await page.keyboard.press("Escape");
    }
    await history.click();
    await dialog.getByText("style-review").waitFor();
    assert.match(await dialog.getByRole("link").first().innerText(), /reviewer.*Failed/s);
    await shot("history-feed");
    await escape(history);
    runs = [...active, ...Array.from({ length: 12 }, (_, i) => run(`internationalization-regression-suite-${i}`, "running", i + 10)), ...ended];
    await visit(dm);
    await fits();
    await bar.getByRole("button", { name: /more active workflows/ }).click();
    assert.equal(await dialog.getByRole("link").count(), 15);
    assert.equal(await dialog.getByText("check-layout").count(), 0);
    await shot("many");
    await page.keyboard.press("Escape");
    await page.locator("dialog.modal").waitFor({ state: "detached" });
    await shot("overflow");
    runs = ended;
    await visit(dm);
    await bar.getByText("No active workflows").waitFor();
    await shot("quiet");
    await fits();
    runs = [active[2]];
    await visit(dm);
    await links.getByText("Listening").waitFor();
    await shot("listening");
    await page.evaluate(() => localStorage.setItem("dyna.theme", "light"));
    await page.reload();
    await links.getByText("Listening").waitFor();
    assert.equal(await page.evaluate(() => document.documentElement.style.colorScheme), "light");
    await shot("light");
    fail = true;
    await visit(dm);
    await bar.getByText("Retry workflows").waitFor();
    fail = false;
    await bar.getByText("Retry workflows").click();
    await links.getByText("Listening").waitFor();
    terminal = false;
    await visit(dm);
    await history.waitFor();
    assert.equal(await picker.count(), 0);
    assert.equal(await direct.count(), 0);
    assert.deepEqual(errors, []);
    console.log(`PASS ${width}: scoped activity, history & graph, late reads, live finish/continue, retry, keyboard, jobs, terminal, tabs, overflow, quiet and read-only`);
    await page.close();
  }
} finally { await browser.close(); }

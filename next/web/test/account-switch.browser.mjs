// npm run build, then node test/account-switch.browser.mjs /path/to/playwright-core/index.mjs [screenshots]
// Intercept every request from the built App. No real engine, accounts or sign-ins.
import assert from "node:assert/strict";
import { mkdir } from "node:fs/promises";
import { fileURLToPath } from "node:url";
const { chromium } = await import(process.argv[2]);
const out = process.argv[3];
if (out) await mkdir(out, { recursive: true });
const dist = fileURLToPath(new URL("../dist/", import.meta.url));
const browser = await chromium.launch({ executablePath: "/usr/bin/chromium", args: ["--no-sandbox"] });
const providers = [
  { id: "openai", displayName: "ChatGPT", connectMethod: "oauth", connectFlow: "callback" },
  { id: "anthropic", displayName: "Claude", connectMethod: "oauth", connectFlow: "callback" },
];
const account = (id, label, provider = "openai", state = "connected") => ({ id, provider, label, state, rooms: [], preferred: [] });
const baseline = [account("a", "Studio"), account("b", "Personal"), account("c", "Archive", "openai", "sign_in_expired"), account("d", "Work", "anthropic")];
const catalog = [...providers, ...[
  ["agy", "Antigravity"], ["opencode-go", "OpenCode Go"], ["kimi", "Kimi"], ["xai", "Grok"], ["zai", "Z.ai"], ["deepseek", "DeepSeek"],
].map(([id, displayName]) => ({ id, displayName, connectMethod: "key", connectFlow: "key" }))];
const roster = catalog.flatMap(({ id }, i) => ["Personal", "Studio", "Work"].slice(0, i < 2 ? 3 : i % 2 + 1)
  .map((label, j) => ({ ...account(`${id}-${j}`, label, id), rooms: j === 1 ? ["r"] : [] })));
const active = catalog.map(({ id }) => ({ provider: id, state: "active", account: `${id}-0` }));
const usage = roster.map(({ id, label, provider }, i) => ({ accountId: id, label, provider, windows: [
  { name: "5 hours", kind: "five_hour", usedPercent: [19, 53, 34, 62, 24, 31][i % 6], seconds: 18000 },
  { name: "Weekly", kind: "weekly", usedPercent: [42, 31, 15, 44, 57, 17][i % 6], seconds: 604800 },
] }));
const held = { provider: "openai", state: "held", account: "a", detail: "The engine stopped during the switch." };
const session = { room: "r", session: "s", name: "root", profile: "astra" };
try {
  for (const width of [1280, 615, 390, 320]) {
    const page = await browser.newPage({ viewport: { width, height: 800 }, hasTouch: width <= 640 });
    page.setDefaultTimeout(5000);
    const errors = [], confirms = [], previews = [];
    page.on("pageerror", e => errors.push(String(e)));
    await page.addInitScript(() => { window.EventSource = class extends EventTarget { close() {} }; });
    const resumes = [];
    const pending = Promise.withResolvers();
    let historical, stale = false;
    let accounts = roster, activations = active, sessions = [session], fail = false;
    await page.route("**/*", async route => {
      const req = route.request(), path = new URL(req.url()).pathname;
      if (!path.startsWith("/v1/")) return route.fulfill({ path: dist + (path.startsWith("/assets/") ? path.slice(1) : "index.html") });
      const method = path.slice(4);
      if (method === "accounts.list" && stale) return route.fulfill({ status: 503, json: { code: "unavailable", message: "Unavailable" } });
      if (method === "accounts.list" && historical) return route.fulfill({ json: historical });
      if (method.startsWith("agy.")) errors.push(method);
      if (method === "accounts.resume") {
        resumes.push(req.postDataJSON());
        if (fail) return route.fulfill({ status: 503, json: { code: "unavailable", message: "Unavailable" } });
        accounts = baseline;
        return route.fulfill({ json: {} });
      }
      if (method === "accounts.activate") {
        const request = req.postDataJSON();
        const preview = { provider: "openai", sessions, ambiguous: [] };
        if (!request.confirm) { previews.push(request); return route.fulfill({ json: preview }); }
        confirms.push(request);
        await pending.promise;
        if (fail) {
          activations = [{ ...held, target: request.account, detail: "The new runtime did not start." }];
          return route.fulfill({ status: 503, json: { code: "unavailable", message: "Switch interrupted." } });
        }
        activations = [{ provider: "openai", state: "active", account: request.account }];
        return route.fulfill({ json: { ...preview, activation: activations[0] } });
      }
      const json = {
        "device.scopes": { scopes: ["read", "operate", "admin"] },
        "room.list": { rooms: [{ id: "r", name: "studio", waiting: [], questions: [], working: [] }], seq: 1 },
        "accounts.list": { accounts, providers: catalog, activations }, "accounts.quota": { accounts: accounts === roster ? usage : [] },
      }[method];
      return route.fulfill({ json: json ?? {} });
    });
    const shot = async name => {
      await page.evaluate(() => document.fonts.ready);
      if (out) await page.screenshot({ path: `${out}/${name}-${width}.png`, animations: "disabled" });
    };
    const dialog = page.getByRole("dialog"), select = dialog.getByRole("combobox");
    const button = name => page.getByRole("button", { name, exact: true });
    const recover = button("Recover ChatGPT"), retry = button("Retry this account"), change = button("Switch ChatGPT account");
    const list = page.getByRole("listbox", { name: "Accounts" });
    const search = page.getByRole("searchbox", { name: "Search accounts" });
    const personal = page.getByRole("option", { name: /Personal/ }).first();
    await page.goto("http://localhost/settings/accounts");
    await list.getByText("42%").first().waitFor();
    await shot("list");
    assert.equal(await page.getByText(/Using Personal/).count(), 0);
    assert.equal(await list.getByRole("button", { name: "Switch ChatGPT account" }).count(), 1);
    assert.ok(await list.evaluate(el => el.scrollWidth === el.clientWidth));
    assert.ok(await personal.getByText("Active").evaluate(el => el.scrollWidth === el.clientWidth));
    // With a group selected, a key on its action should neither fold the group nor open any row.
    await list.press("Home");
    await page.keyboard.press("Tab");
    assert.ok(await change.evaluate(el => document.activeElement === el));
    await page.keyboard.press("Enter");
    await dialog.getByText("1 session affected").waitFor();
    await button("Cancel").click();
    await list.getByRole("option", { name: "ChatGPT, 3, open" }).waitFor();
    assert.ok(await change.evaluate(el => document.activeElement === el));

    // Neither a previous heading nor its paused account should pull Tab into the drawing margin.
    accounts = roster.map(a => a.id === "openai-0" ? { ...a, pauseReason: "quota_reached" } : a);
    await page.reload();
    await button("Clear quota hold").waitFor();
    await list.press("Home");
    await list.press("ArrowDown");
    assert.ok(await list.getAttribute("aria-activedescendant"));
    const claude = button("Switch Claude account");
    const boundary = await list.getByRole("option", { name: "Claude, 3, open" }).evaluate(el =>
      el.getBoundingClientRect().top - el.closest("[role=listbox]").getBoundingClientRect().top);
    for (const top of [boundary - 2, 260]) {
      await list.focus();
      await list.evaluate((el, y) => { el.scrollTop = y; }, top);
      await page.locator('[role="listbox"][aria-activedescendant]').waitFor({ state: "detached" });
      await page.keyboard.press("Tab");
      assert.ok(await claude.evaluate(el => document.activeElement === el));
      assert.equal(await list.evaluate(el => el.scrollTop), top);
    }

    // The same control stays pinned beyond the virtualization margin, without a second (hidden) tab stop.
    accounts = [...roster, ...Array.from({ length: 30 }, (_, i) => account(`extra-${i}`, `Work ${i}`))];
    await page.reload();
    await change.waitFor();
    await list.evaluate(el => el.scrollTop = 480);
    await personal.waitFor({ state: "detached" });
    assert.equal(await list.locator('button[aria-label="Switch ChatGPT account"]').count(), 1);
    const box = await change.boundingBox(), frame = await list.boundingBox();
    assert.ok(box.y >= frame.y && box.y < frame.y + 12 && box.x > frame.x + frame.width / 2);
    await change.click();
    await dialog.getByText("1 session affected").waitFor();
    await button("Cancel").click();
    assert.equal(await list.evaluate(el => el.scrollTop), 480);
    assert.deepEqual(previews.splice(0), [{ account: "openai-1" }, { account: "openai-1" }]);
    assert.deepEqual(confirms, []);

    // Search can hide ordinary actions but not recovery or a switch in progress.
    accounts = roster;
    activations = [{ ...held, account: "openai-0" }, { ...active[1], state: "draining" }, { ...active[2], state: "switching", target: "agy-0" }, ...active.slice(3)];
    await page.reload();
    await recover.waitFor();
    await search.fill("DeepSeek");
    await page.getByText(/Finishing work on Personal/).waitFor();
    await page.getByText(/Switching to Personal/).waitFor();
    await recover.waitFor();
    await button("Switch DeepSeek account").waitFor();
    stale = true;
    await page.evaluate(() => window.dispatchEvent(new Event("focus")));
    await page.getByText(/could not be refreshed/).waitFor();
    assert.equal(await recover.count(), 0);
    assert.equal(await button("Switch DeepSeek account").count(), 0);
    stale = false;
    await button("Refresh").click();
    await recover.waitFor();

    accounts = baseline; activations = [held];
    await page.reload();
    await page.getByRole("option", { name: /Studio/ }).waitFor();
    await shot("accounts");
    await recover.click();
    await dialog.getByText("1 session affected").waitFor();
    assert.deepEqual(previews, [{ account: "a" }]);
    assert.equal(await select.inputValue(), "a");
    assert.deepEqual(await select.locator("option").allTextContents(), ["Personal", "Studio"]);
    await shot("retry");
    await button("Cancel").click();
    assert.deepEqual(confirms, []);

    // A new target or a changed impact invalidates the review, not just a change of account in the picker.
    await recover.click();
    await dialog.getByText("1 session affected").waitFor();
    accounts = [...baseline, account("e", "Second", "anthropic")];
    activations = [{ ...held, target: "b" }, { provider: "anthropic", state: "active", account: "d" }];
    await retry.click();
    await page.getByText(/Review the switch again/).waitFor();
    await recover.click();
    await dialog.getByText("1 session affected").waitFor();
    assert.equal(await select.inputValue(), "b");
    sessions = [{ ...session, hold: "room_denied" }];
    await retry.click();
    await page.getByText(/Review the switch again/).waitFor();
    assert.deepEqual(confirms, []);

    await recover.click();
    await dialog.getByText(/does not serve the room/).waitFor();
    await retry.evaluate(button => { button.click(); button.click(); });
    await search.fill("Claude");
    await page.getByText(/Switching to Personal/).waitFor();
    assert.ok(await button("Switch Claude account").isDisabled());
    await search.clear();
    pending.resolve();
    await change.waitFor();
    assert.deepEqual(confirms, [{ account: "b", confirm: true }]);
    await personal.getByText("Active").waitFor();
    await change.click();
    await dialog.getByText(/does not serve the room/).waitFor();
    assert.deepEqual(await select.locator("option").allTextContents(), ["Studio"]);
    await shot("switch");
    fail = true;
    await button("Switch account").click();
    await page.getByText(/new runtime did not start/).waitFor();
    assert.deepEqual(confirms[1], { account: "a", confirm: true });
    await recover.click();
    await select.selectOption("b");
    await dialog.getByText(/does not serve the room/).waitFor();
    fail = false;
    await button("Switch account").click();
    await change.waitFor();
    assert.deepEqual(confirms[2], { account: "b", confirm: true });
    activations = [{ provider: "openai", state: "held" }];
    await page.reload();
    await page.getByText("On hold").waitFor();
    assert.equal(await recover.count(), 0);
    assert.equal(await button("Switch Claude account").count(), 0);
    // The provider can be active on an account that is itself limited.
    const previous = [...confirms, ...previews];
    accounts = baseline.map(a => a.id === "b" ? { ...a, pauseReason: "quota_reached" } : a);
    activations = [{ provider: "openai", state: "active", account: "b" }];
    await page.reload();
    await personal.getByText("Active").waitFor();
    await personal.getByTitle("Limited").waitFor();
    await shot("active-limited");
    // Studio ran out of quota and Personal is now serving. Clearing an indefinite hold never switches back.
    accounts = baseline.map(a => a.id === "a" ? { ...a, pauseReason: "quota_reached" } : a);
    await page.reload();
    await personal.getByText("Active").waitFor();
    await shot("quota");
    const clear = button("Clear quota hold");
    assert.equal(await change.count(), 1);
    assert.ok(await change.isDisabled());
    assert.ok(await change.getAttribute("aria-describedby"));
    assert.ok(await list.evaluate(el => el.scrollWidth === el.clientWidth));
    const listWidth = await list.evaluate(el => el.clientWidth);
    const reason = list.getByText("Clear a quota hold to switch");
    assert.equal(await reason.isVisible(), listWidth > 480);
    assert.equal(await clear.count(), 1);
    fail = true;
    await clear.evaluate(button => { button.click(); button.click(); });
    await page.getByText(/Could not clear/).waitFor();
    assert.deepEqual(resumes, [{ accountId: "a" }]);
    await page.getByRole("option", { name: /Studio/ }).click();
    const detail = page.getByRole("complementary", { name: "Studio" });
    await detail.getByText(/does not switch accounts/).waitFor();
    await shot("quota-detail");
    fail = false;
    await detail.getByRole("button", { name: "Clear quota hold" }).click();
    await clear.first().waitFor({ state: "detached" });
    assert.equal(await page.getByText(/Could not clear/).count(), 0);
    assert.deepEqual(resumes, [{ accountId: "a" }, { accountId: "a" }]);
    assert.deepEqual([...confirms, ...previews], previous);
    if (width <= 640) await button("Back to Accounts").click();
    await personal.getByText("Active").waitFor();
    await page.locator('button[aria-label="Switch ChatGPT account"]:enabled').waitFor();
    // An unchecked ("unknown") standby account on ChatGPT can still be switched to.
    accounts = [account("a", "Studio"), account("u", "Unchecked", "openai", "unknown")];
    activations = [{ provider: "openai", state: "active", account: "a" }];
    await page.reload();
    await page.getByRole("option", { name: /Unchecked/ }).waitFor();
    assert.ok(await change.isEnabled());
    await change.click();
    await dialog.getByText("1 session affected").waitFor();
    assert.equal(await select.inputValue(), "u");
    await button("Cancel").click();
    previous.push({ account: "u" });
    // An imported CLI sign-in has no entry in Add and must not be presented as a key or a proxy account.
    accounts = [account("v1", "Studio", "vibe"), account("v2", "Personal", "vibe")];
    activations = [{ provider: "vibe", state: "active", account: "v1" }];
    await page.goto("http://localhost/settings/accounts/v2");
    await page.getByText("Mistral Vibe · Stored, not in use").waitFor();
    await button("Switch Mistral Vibe account").waitFor();
    assert.doesNotMatch(await page.locator("body").innerText(), /API key|Serves|Preferred by|Sign in again/);
    await shot("vibe");
    await button("Remove").click();
    await dialog.getByText("Dyna deletes its imported sign-in.").waitFor();
    // Switching a text-only draft to Vibe requires explicit permission to send images.
    await page.goto("http://localhost/settings/profiles");
    await page.getByRole("button", { name: /^New( profile)?$/ }).first().click();
    const editor = page.locator(".editor"), images = editor.getByRole("switch", { name: /Images/ });
    const provider = editor.getByRole("combobox", { name: /Provider/ });
    await images.uncheck();
    await editor.getByText(/Turn on Images below/).waitFor();
    assert.ok(await provider.getByRole("option", { name: "Mistral Vibe" }).isDisabled());
    assert.equal(await images.isChecked(), false);
    await images.check();
    await provider.selectOption("mistral");
    assert.equal(await images.count(), 0);
    assert.equal(await editor.getByText("Compact at").count(), 0);
    // Even a list that still names an old host and an unfinished switch offers no activation or host-copy action.
    historical = {
      providers: [{ id: "agy", displayName: "Antigravity", connectMethod: "oauth", connectFlow: "code" }],
      accounts: [{ ...account("saved", "Saved", "agy"), active: true }], agySwitch: { target: "saved", host: "old-host" },
    };
    await page.goto("http://localhost/settings/accounts/saved");
    await page.getByText("Antigravity · Stored, not in use").waitFor();
    assert.equal(await page.getByText(/Finish switch|Use this account|old-host/).count(), 0);
    assert.equal(await button("Switch Antigravity account").count(), 0);
    assert.deepEqual([...confirms, ...previews], previous);
    assert.deepEqual(errors, []);
    console.log(`PASS at ${width}px`);
    await page.close();
  }
} finally { await browser.close(); }

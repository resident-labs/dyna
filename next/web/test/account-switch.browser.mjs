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
const held = { provider: "openai", state: "held", account: "a", detail: "The engine stopped during the switch." };
const session = { room: "r", session: "s", name: "root", profile: "astra" };
try {
  for (const width of [1280, 390, 320]) {
    const page = await browser.newPage({ viewport: { width, height: 800 }, hasTouch: width < 600 });
    page.setDefaultTimeout(5000);
    const errors = [], confirms = [], previews = [];
    page.on("pageerror", e => errors.push(String(e)));
    await page.addInitScript(() => { window.EventSource = class extends EventTarget { close() {} }; });
    const resumes = [];
    let historical;
    let accounts = baseline, activations = [held], sessions = [session], fail = false;
    await page.route("**/*", async route => {
      const req = route.request(), path = new URL(req.url()).pathname;
      if (!path.startsWith("/v1/")) return route.fulfill({ path: dist + (path.startsWith("/assets/") ? path.slice(1) : "index.html") });
      const method = path.slice(4);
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
        "accounts.list": { accounts, providers, activations }, "accounts.quota": { accounts: [] },
      }[method];
      return route.fulfill({ json: json ?? {} });
    });
    const shot = async name => {
      await page.evaluate(() => document.fonts.ready);
      if (out) await page.screenshot({ path: `${out}/${name}-${width}.png`, animations: "disabled" });
    };
    await page.goto("http://localhost/settings/accounts");
    await page.getByRole("option", { name: /Studio/ }).waitFor();
    await shot("accounts");
    const dialog = page.getByRole("dialog"), select = dialog.getByRole("combobox");
    const button = name => page.getByRole("button", { name, exact: true });
    const recover = button("Recover ChatGPT"), retry = button("Retry this account"), change = button("Switch ChatGPT account");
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
    activations = [{ ...held, target: "b" }];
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
    await change.waitFor();
    assert.deepEqual(confirms, [{ account: "b", confirm: true }]);
    await page.getByText(/Using Personal/).waitFor();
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
    // Studio ran out of quota and Personal is now serving. Clearing an indefinite hold never switches back.
    const previous = [...confirms, ...previews];
    activations = [{ provider: "openai", state: "active", account: "b" }];
    accounts = baseline.map(a => a.id === "a" ? { ...a, pauseReason: "quota_reached" } : a);
    await page.reload();
    await page.getByText(/Using Personal/).waitFor();
    await shot("quota");
    const clear = button("Clear quota hold");
    assert.equal(await change.count(), 0);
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
    if (width < 600) await button("Back to Accounts").click();
    await page.getByText(/Using Personal/).waitFor();
    await change.waitFor();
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

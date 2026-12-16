// npm run build, then node test/profile-window.browser.mjs /path/to/playwright-core/index.mjs
// Exercise the built Settings editor against a local profile.list/profile.set fixture.
import assert from "node:assert/strict";
import { fileURLToPath } from "node:url";
const { chromium } = await import(process.argv[2]);
const dist = fileURLToPath(new URL("../dist/", import.meta.url));
const browser = await chromium.launch({ executablePath: "/usr/bin/chromium", args: ["--no-sandbox"] });
try {
  for (const width of [1360, 390, 320]) {
    const page = await browser.newPage({ viewport: { width, height: 800 }, hasTouch: width < 600 });
    page.setDefaultTimeout(5000);
    const errors = [];
    page.on("pageerror", error => errors.push(String(error)));
    await page.addInitScript(() => { window.EventSource = class extends EventTarget { close() {} }; });
    let profile = { name: "flash", provider: "openai", harness: "pig", model: "m", thinking: "max", description: "", allowedModels: ["m"],
      contextWindow: 272000, compactTokens: 240000, maxConcurrent: 4, taste: 0, diagnostics: 0, intelligence: 0, cost: 0 };
    await page.route("**/*", async route => {
      const request = route.request(), path = new URL(request.url()).pathname;
      if (!path.startsWith("/v1/")) return route.fulfill({ path: dist + (path.startsWith("/assets/") ? path.slice(1) : "index.html") });
      if (path === "/v1/profile.set") profile = request.postDataJSON().profile;
      const json = {
        "device.scopes": { scopes: ["read", "operate", "admin"] },
        "room.list": { rooms: [{ id: "r", name: "studio", waiting: [], questions: [], working: [] }], seq: 1 },
        "profile.list": { profiles: [{ profile, inUse: 0 }] },
      }[path.slice(4)];
      return route.fulfill({ json: json ?? {} });
    });
    await page.goto("http://localhost/settings/profiles/flash");
    const editor = page.locator(".editor"), provider = editor.getByRole("combobox", { name: /Provider/ });
    const size = editor.getByLabel("Context size"), compact = editor.getByLabel("Compact at");
    const save = editor.getByRole("button", { name: "Save" });
    assert.equal(await size.inputValue(), "272,000");
    assert.equal(await compact.inputValue(), "240,000");
    assert.ok(await editor.evaluate(el => el.scrollWidth <= el.clientWidth));
    await size.fill("1M");
    await size.blur();
    assert.equal(await size.getAttribute("aria-invalid"), "true");
    assert.ok(await save.isDisabled());
    await size.fill("1000000");
    await compact.fill("");
    // A background refresh or a temporary provider change must not erase an unsaved edit.
    const refreshed = page.waitForResponse("**/v1/profile.list");
    await page.evaluate(() => window.dispatchEvent(new Event("focus")));
    await refreshed;
    await provider.selectOption("google");
    assert.equal(await size.count(), 0);
    await provider.selectOption("openai");
    await editor.getByLabel("Model", { exact: true }).fill("m");
    assert.equal(await size.inputValue(), "1,000,000");
    await save.click();
    await editor.getByText("Saved.").waitFor();
    assert.equal(profile.contextWindow, 1_000_000);
    assert.equal(profile.compactTokens, 0);
    await page.reload();
    assert.equal(await size.inputValue(), "1,000,000");
    await size.fill("");
    await compact.fill("-120000");
    assert.ok(await save.isDisabled());
    await compact.fill("120,000");
    await save.click();
    await editor.getByText("Saved.").waitFor();
    assert.equal(profile.contextWindow, 0);
    assert.equal(profile.compactTokens, 120_000);
    await size.fill("500000");
    await provider.selectOption("mistral");
    assert.equal(await size.count(), 0);
    await save.click();
    await editor.getByText("Saved.").waitFor();
    assert.equal(profile.harness, "vibe");
    assert.equal(profile.contextWindow, undefined);
    assert.deepEqual(errors, []);
    console.log(`PASS at ${width}px`);
    await page.close();
  }
} finally { await browser.close(); }

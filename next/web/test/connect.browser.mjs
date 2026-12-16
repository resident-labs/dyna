// Build first, then node test/connect.browser.mjs /path/to/playwright-core/index.mjs [screenshots]
// All requests, including the relay round trip, stay in this fixture.
import assert from "node:assert/strict";
import { generateKeyPairSync, sign } from "node:crypto";
import { mkdir } from "node:fs/promises";
import { fileURLToPath } from "node:url";
import { fingerprint } from "../src/lib/connect.ts";
import { qrPath } from "../src/lib/qr.ts";
const { chromium } = await import(process.argv[2]);
const out = process.argv[3];
if (out) await mkdir(out, { recursive: true });
const dist = fileURLToPath(new URL("../dist/", import.meta.url));
const browser = await chromium.launch({ executablePath: "/usr/bin/chromium", args: ["--no-sandbox"] });
const local = "http://dyna.localhost:7790", tunnel = "https://studio.example.test", relay = "https://connect.example.test";
const machine = "studio", code = "ABCD-EFGH", approval = `${relay}/link?code=${code}`;
const { privateKey, publicKey } = generateKeyPairSync("ed25519");
const key = publicKey.export({ format: "jwk" }).x, print = await fingerprint(key);
try {
  for (const width of [1280, 390, 320]) {
    const phone = width < 640;
    const page = await browser.newPage({ viewport: { width, height: width === 320 ? 568 : 800 }, hasTouch: phone });
    page.setDefaultTimeout(5000);
    const errors = [];
    page.on("pageerror", err => errors.push(err.message));
    await page.addInitScript(() => {
      window.EventSource = class extends EventTarget { close() {} };
      Object.defineProperty(navigator, "clipboard", { value: { async writeText(text) { window.copied = text; } } });
    });
    let state = "idle", missing = false, reachable = true, signedIn = true, refuse = true, probes = 0;
    let expires, expectedKey = print, reportedRelay = relay;
    await page.clock.install();
    await page.route("**/*", async route => {
      const { pathname, origin, searchParams } = new URL(route.request().url());
      if (origin === relay && pathname === "/open") {
        // The relay returns the signed-in browser to its own origin.
        const fragment = new URLSearchParams({ code: "invented", mid: machine, mk: key, state: searchParams.get("state") });
        return route.fulfill({ contentType: "text/html", body: `<a href="${tunnel}/connect#${fragment}">Open studio</a>` });
      }
      if (origin !== local && origin !== tunnel) return route.abort();
      if (pathname === "/connect/v1/hello") {
        probes++;
        if (!reachable) return route.abort();
        const nonce = searchParams.get("nonce");
        const sig = sign(null, Buffer.from(`dyna-connect-hello.v1\n${machine}\n${origin}\n${nonce}`), privateKey).toString("base64url");
        return route.fulfill({ headers: { "Access-Control-Allow-Origin": "*" }, json: { machine, nonce, origin, key, sig, relay: reportedRelay } });
      }
      if (pathname === "/api/connect/session") return route.fulfill({ status: refuse ? 403 : 200, json: {} });
      if (pathname.startsWith("/api/") || (!signedIn && pathname.startsWith("/v1/"))) return route.fulfill({ status: 403, body: "forbidden" });
      if (!pathname.startsWith("/v1/")) return route.fulfill({ path: dist + (pathname.startsWith("/assets/") ? pathname.slice(1) : "index.html") });
      if (pathname === "/v1/connect.start") state = "pending";
      if (pathname === "/v1/connect.cancel") state = "canceled";
      const linked = state === "linked";
      const json = {
        "room.list": { rooms: [{ id: "r", name: "studio", waiting: [], questions: [], working: [] }], seq: 1 },
        "device.list": { devices: [] }, "device.scopes": { scopes: ["read", "operate", "admin"] },
        "connect.status": { attempt: { state, expires }, linked, connectorMissing: missing, routes: [local], fingerprint: expectedKey,
          ...state === "pending" && { url: approval, code }, ...linked && { tunnel, relay } },
      }[pathname.slice(4)];
      return route.fulfill({ json: json ?? {} });
    });
    const button = name => page.getByRole("button", { name, exact: true });
    const press = name => phone ? button(name).tap() : button(name).click();
    const shot = async name => {
      await page.evaluate(() => document.fonts.ready);
      assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), width);
      if (out) await page.screenshot({ path: `${out}/${name}-${width}.png`, animations: "disabled" });
    };
    await page.goto(`${local}/settings/devices/connect`);
    await button("Turn on Connect").waitFor();
    expires = await page.evaluate(() => Date.now() + 300000);
    await press("Turn on Connect");
    const open = page.getByRole("link", { name: "Open approval page" });
    assert.equal(await open.getAttribute("href"), approval);
    await shot("approval");
    const qr = page.getByRole("img", { name: "QR code for the approval page" });
    if (phone) assert.equal(await qr.count(), 0);
    else assert.equal(await qr.locator("path").getAttribute("d"), qrPath(approval).d);
    await press("Copy link");
    assert.equal(await page.evaluate(() => window.copied), approval);
    await page.clock.fastForward(301000);
    await page.getByText(/approval link expired/).waitFor();
    assert.equal(await open.count(), 0);
    assert.equal(await qr.count(), 0);
    await press("Cancel");
    await button("Turn on Connect").waitFor();
    expires = await page.evaluate(() => Date.now() + 300000);
    await press("Turn on Connect");
    await open.waitFor();
    state = "linked";
    await page.clock.fastForward(3100);
    const address = page.getByRole("link", { name: "Open Dyna" });
    assert.equal(await address.getAttribute("href"), tunnel);
    assert.equal(probes, 0, "the new address isn't in this document’s connect-src yet");
    await shot("new-link");
    await press("Reload to check");
    await page.getByText(/verified the machine key/).waitFor();
    await shot("linked");
    await press("Copy address");
    assert.equal(await page.evaluate(() => window.copied), tunnel);
    expectedKey = "another-machine";
    await page.reload();
    await page.getByRole("alert").filter({ hasText: /prove/ }).waitFor();
    assert.equal(await address.count(), 0);
    expectedKey = print;
    reachable = false;
    await press("Reload to check");
    await page.getByText(/couldn’t reach/).waitFor();
    await shot("unreachable");
    const attempts = probes;
    missing = true;
    await press("Reload to check");
    await page.getByText("cloudflared", { exact: true }).waitFor();
    await shot("missing");
    assert.equal(probes, attempts);

    // Only dyna.localhost goes straight to pairing. Elsewhere keep sign-in,
    // native Back, and the requested path and query after a failed callback.
    signedIn = false;
    reachable = true;
    await page.goto(local);
    await page.getByLabel("Pairing code").waitFor();
    assert.equal(await button("Back to sign in").count(), 0);
    const room = `${tunnel}/r/studio?view=thread`;
    await page.goto(room);
    await page.getByText(print).waitFor();
    await shot("sign-in");
    await press("Pair with a code instead");
    await shot("pair");
    await press("Back to sign in");
    await press("Pair with a code instead");
    await page.goBack();
    await press("Sign in with Resident Labs");
    await page.getByText("Open studio").click();
    await button("Sign in again").waitFor();
    assert.equal(page.url(), `${tunnel}/connect`);
    await press("Sign in again");
    await page.waitForURL(room);
    await page.getByText("Signed out", { exact: true }).waitFor();
    reportedRelay = "https://changed.example.test";
    await page.reload();
    await page.getByText("Do not continue").waitFor();
    assert.equal(await page.getByRole("button").count(), 0);
    reportedRelay = relay;
    refuse = false;
    const handoff = new URLSearchParams({ handoff: "invented", mid: machine, mk: key, relay, return: "/r/studio?view=thread" });
    await page.goto(`${local}/connect#${handoff}`);
    await page.waitForURL(`${local}/r/studio?view=thread`);
    await page.getByLabel("Pairing code").waitFor();
    reportedRelay = "https://changed.example.test";
    await page.reload();
    await page.getByText("Do not continue").waitFor();
    assert.equal(await page.getByRole("button").count(), 0);
    reportedRelay = relay;
    await page.goto(`${tunnel}/#pair=ABCDE12345`);
    await page.getByText(/You opened a pairing link/).waitFor();
    assert.equal(new URL(page.url()).hash, "");
    assert.deepEqual(errors, []);
    await page.close();
    console.log(`PASS at ${width}px`);
  }
} finally { await browser.close(); }

// Start a production build of dyna-webdev -fixture empty. WEBDEV_LOG points at its login log.
// WEBDEV_LOG=... node test/inline-visuals.browser.mjs /path/to/playwright/index.mjs
import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
const { chromium } = await import(process.argv[2]);
const browser = await chromium.launch({ executablePath: "/usr/bin/chromium", args: ["--no-sandbox", "--host-resolver-rules=MAP dyna.localhost 127.0.0.1"] });
try {
  const page = await browser.newPage({ hasTouch: true, viewport: { width: 390, height: 844 } });
  page.setDefaultTimeout(8000);
  const errors = [], files = [];
  page.on("pageerror", error => errors.push(error.message));
  page.on("console", message => { if (message.type() === "error") errors.push(message.text()); });
  page.on("request", request => {
    if (new URL(request.url()).pathname.startsWith("/v1/files/")) files.push(request.resourceType());
  });
  // The local fixture has no Connect relay.
  await page.route("**/api/connect/routes", route => route.fulfill({ json: {} }));
  await page.goto((await readFile(process.env.WEBDEV_LOG, "utf8")).split("\n")[0]);
  const link = page.locator(".rail a[href^='/r/']").first();
  const room = (await link.getAttribute("href")).split("/")[2];
  await page.goto(new URL(`/r/${room}`, page.url()).href);
  await page.locator("[data-app-ready=true]").waitFor();
  const html = `<script>window.initial = document.documentElement.dataset.theme; window.instance = Math.random()</script>
    <button onclick="dyna.send('Use this budget')">Apply</button>`;
  const attachment = await page.evaluate(async ({ room, html }) => {
    const file = await fetch(`/v1/files?room=${room}&name=budget.htm`, { method: "POST", headers: { "Content-Type": "text/html" }, body: html });
    if (!file.ok) throw Error(await file.text());
    const text = 'Before\n```visual title="Report"\n<div style="height:100vh">Chart</div>\n```\nAfter\n```visual\n<script>throw Error()</script>';
    const attachment = await file.json();
    const post = await fetch("/v1/post", { method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ room, text, attachments: [attachment], home: { kind: "feed" } }) });
    if (!post.ok) throw Error(await post.text());
    return attachment;
  }, { room, html });
  await page.getByText("Preparing visual…").waitFor();
  const chart = page.frameLocator('iframe[title="Report"]'), tool = page.frameLocator('iframe[title="budget.htm"]');
  await chart.getByText("Chart").waitFor();
  const apply = tool.getByText("Apply");
  await apply.waitFor();
  assert.deepEqual(files, ["document", "document"]);
  const id = await apply.evaluate(() => window.instance);
  assert.deepEqual(await apply.evaluate(() => [window.initial, window.origin]), ["dark", "null"]);
  await page.evaluate(() => window.dispatchEvent(new StorageEvent("storage", { key: "dyna.theme", newValue: "light" })));
  await tool.locator('html[data-theme="light"]').waitFor();
  await chart.locator('html[data-theme="light"]').waitFor();
  assert.equal(await apply.evaluate(() => window.instance), id);
  const height = () => chart.locator("body").evaluate(() => innerHeight);
  const initial = await height();
  await chart.locator("body").evaluate(async () => {
    for (let i = 0; i < 10; i++) await new Promise(requestAnimationFrame);
  });
  assert.equal(await height(), initial);
  await chart.locator("div").evaluate(node => node.style.height = "1600px");
  await page.waitForFunction(() => document.querySelector('iframe[title="Report"]').offsetHeight === 1200);
  await chart.locator("div").evaluate(node => node.style.height = "120px");
  await page.waitForFunction(() => document.querySelector('iframe[title="Report"]').offsetHeight === 128);
  const visual = page.locator(".visual").last();
  assert.equal(await visual.locator(".actions").evaluate(node => getComputedStyle(node).opacity), "1");
  const toolbarClear = () => visual.evaluate(node => node.querySelector(".actions").getBoundingClientRect().bottom <= node.querySelector("iframe").getBoundingClientRect().top);
  assert.ok(await toolbarClear());
  await visual.getByTitle("Source").click();
  await page.waitForFunction(html => document.querySelector(".source")?.textContent === html, html);
  await visual.getByTitle("Source").click();
  await visual.getByTitle("Expand").click();
  await page.locator("dialog:modal").waitFor();
  assert.ok(await toolbarClear());
  assert.equal(await apply.evaluate(() => innerHeight), 844 - 44);
  await apply.evaluate(node => node.style.height = "180px");
  await apply.evaluate(async () => {
    await new Promise(requestAnimationFrame);
    await new Promise(requestAnimationFrame);
    if (window.dyna.contentHeight < 180) throw Error("Expanded frame did not remeasure");
  });
  await apply.press("Escape");
  await page.locator("dialog:modal").waitFor({state:"detached"});
  assert.equal(await apply.evaluate(() => window.instance), id);
  await page.waitForFunction(() => document.querySelector('iframe[title="budget.htm"]').offsetHeight >= 180);
  await apply.evaluate(node => node.style.height = "");
  await page.waitForFunction(() => document.querySelector('iframe[title="budget.htm"]').offsetHeight === 56);
  await apply.click();
  await visual.locator(".confirm").waitFor();
  assert.ok(await visual.evaluate(node => node.querySelector(".confirm").getBoundingClientRect().top >= node.querySelector("iframe").getBoundingClientRect().bottom));
  await visual.getByText("Cancel").click();
  await apply.click();
  const sent = page.waitForResponse(response => new URL(response.url()).pathname === "/v1/post");
  await visual.getByText("Send", { exact: true }).click();
  const response = await sent;
  assert.ok(response.ok());
  assert.equal(response.request().postDataJSON().home, undefined);
  assert.deepEqual(files, ["document", "document", "fetch"]);
  // Move across two sandboxed frames and back to the room header.
  const desktop = await browser.newPage({ storageState: await page.context().storageState(), viewport: { width: 1280, height: 960 } });
  desktop.setDefaultTimeout(8000);
  desktop.on("pageerror", error => errors.push(error.message));
  await desktop.route("**/api/connect/routes", route => route.fulfill({ json: {} }));
  await desktop.goto(page.url());
  await desktop.frameLocator('iframe[title="budget.htm"]').getByText("Apply").waitFor();
  assert.equal(await desktop.locator(".visual").count(), 2);
  for (const item of await desktop.locator(".visual").all()) {
    await item.hover();
    await desktop.waitForFunction(node => getComputedStyle(node).opacity === "1", await item.locator(".actions").elementHandle());
  }
  await desktop.mouse.move(250, 20);
  await desktop.waitForFunction(() => [...document.querySelectorAll(".visual .actions")].every(node => getComputedStyle(node).opacity === "0"));
  const session = await desktop.locator("a.member").first().getAttribute("data-key");
  const home = { kind: "dm", session };
  await desktop.evaluate(async ({ room, home, html, attachment }) => {
    const text = '```visual title="Budget"\n' + html + '\n```';
    const response = await fetch("/v1/post", { method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ room, text, attachments: [attachment], home }) });
    if (!response.ok) throw Error(await response.text());
  }, { room, home, html, attachment });
  await desktop.locator("a.member").first().click();
  for (const title of ["Budget", "budget.htm"]) {
    const item = desktop.locator(`.visual:has(iframe[title="${title}"])`).first();
    await item.frameLocator("iframe").getByText("Apply").click();
    const sent = desktop.waitForResponse(response => new URL(response.url()).pathname === "/v1/post");
    await item.getByText("Send", { exact: true }).click();
    const response = await sent;
    assert.deepEqual(response.request().postDataJSON().home, home);
    assert.ok(response.ok());
  }
  // Sharing publishes just the selected source. The same UI manages a link
  // after reopening the dialog, including inside a fullscreen visual.
  const links = new Map();
  const uploads = [];
  await desktop.route("**/v1/visual-share/**", async route => {
    const req = route.request(), url = new URL(req.url());
    if (req.method() === "PUT") {
      uploads.push([url.searchParams.get("hours"), req.postData()]);
      links.set(url.pathname, { url: "https://example.test/link", path: "/link", expires: Date.now() + 3600000 });
    } else if (req.method() === "DELETE" && req.headers()["x-visual-link"] === "/link") links.delete(url.pathname);
    await route.fulfill({ json: links.get(url.pathname) ?? {} });
  });
  for (const title of ["Budget", "budget.htm"]) {
    const item = desktop.locator(`.visual:has(iframe[title="${title}"])`).first();
    await item.hover();
    await item.getByTitle("Expand").click();
    await item.getByTitle("Share visual").click();
    await item.getByText("1 hour", { exact: true }).click();
    await item.getByText("Create link").click();
    await item.getByText("Copy link").waitFor();
    await desktop.keyboard.press("Escape");
    await item.locator(".actions").getByTitle("Close", { exact: true }).click();
    await desktop.mouse.move(10, 10);
    await item.hover();
    await item.getByTitle("Share visual").click();
    await item.getByText("Revoke link").click();
    await item.getByText("Link revoked.").waitFor();
    await desktop.keyboard.press("Escape");
  }
  assert.deepEqual(uploads.map(([hours, text]) => [hours, text.trim()]), [["1", html], ["1", html]]);
  assert.equal(links.size, 0);
  assert.deepEqual(errors, []);
} finally { await browser.close(); }

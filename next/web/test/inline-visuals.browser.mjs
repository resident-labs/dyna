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
  await page.evaluate(async ({ room, html }) => {
    const file = await fetch(`/v1/files?room=${room}&name=budget.htm`, { method: "POST", headers: { "Content-Type": "text/html" }, body: html });
    if (!file.ok) throw Error(await file.text());
    const text = 'Before\n```visual title="Report"\n<div style="height:100vh">Chart</div>\n```\nAfter\n```visual\n<script>throw Error()</script>';
    const post = await fetch("/v1/post", { method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ room, text, attachments: [await file.json()], home: { kind: "feed" } }) });
    if (!post.ok) throw Error(await post.text());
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
  await visual.getByTitle("Source").click();
  await page.waitForFunction(html => document.querySelector(".source")?.textContent === html, html);
  await visual.getByTitle("Source").click();
  await visual.getByTitle("Expand").click();
  await page.locator("dialog:modal").waitFor();
  assert.equal(await apply.evaluate(() => innerHeight), 844);
  await apply.press("Escape");
  await page.locator("dialog:modal").waitFor({state:"detached"});
  assert.equal(await apply.evaluate(() => window.instance), id);
  await apply.click();
  await visual.getByText("Cancel").click();
  await apply.click();
  const sent = page.waitForResponse(response => new URL(response.url()).pathname === "/v1/post");
  await visual.getByText("Send", { exact: true }).click();
  assert.ok((await sent).ok());
  assert.deepEqual(files, ["document", "document", "fetch"]);
  assert.deepEqual(errors, []);
} finally { await browser.close(); }

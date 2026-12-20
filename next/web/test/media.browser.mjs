// Run against Vite: node test/media.browser.mjs /path/to/playwright/index.mjs
import assert from "node:assert/strict";
const { chromium } = await import(process.argv[2]);
const browser = await chromium.launch({ executablePath: "/usr/bin/chromium", args: ["--no-sandbox"] });
try {
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  const errors = [], requests = [];
  page.on("pageerror", e => { errors.push(String(e)); console.log(e); });
  const svg = (width, height) => ({contentType:"image/svg+xml", body:`<svg xmlns="http://www.w3.org/2000/svg" width="${width}" height="${height}"><rect width="100%" height="100%" fill="teal"/></svg>`});
  const tall = Promise.withResolvers(), thumb = Promise.withResolvers();
  await page.route("**/v1/**", async route => {
    const request = route.request(), path = new URL(request.url()).searchParams.get("path");
    requests.push([path, request.headers().range]);
    if (path === "tall.png") tall.resolve(route);
    else if (path === "demo.mp4") return;
    else if (path === "wide.png") await route.fulfill(svg(1600, 400));
    else if (path === "example.ts") await route.fulfill({contentType:"text/plain",body:"const answer = 42;"});
    else if (path === "page.html") await route.fulfill({contentType:"text/html",body:"Hello"});
    else thumb.resolve(route);
  });
  await page.goto("http://127.0.0.1:5173/test/media.html");
  async function updates(selector) {
    await page.locator(selector).waitFor();
    const n = requests.length;
    assert.ok(await page.locator(selector).evaluate(async node => {
      for (let i = 0; i < 10; ++i) {
        window.dispatchEvent(new MessageEvent("message", {data:"update"}));
        await new Promise(requestAnimationFrame);
        if (!node.isConnected) return false;
      }
      return true;
    }), selector + " kept its DOM node");
    assert.equal(requests.length, n, selector + " was not fetched again");
  }
  const image = page.locator(".stage img"), next = page.locator(".following");
  await page.waitForFunction(() => document.querySelector(".stage img")?.naturalWidth === 1600);
  await updates(".stage img");
  const wide = await image.elementHandle();
  await next.click();
  await page.waitForFunction(() => document.querySelector(".stage img")?.alt === "tall.png");
  assert.equal(await wide.evaluate(node => node.isConnected), false);
  assert.equal(await image.evaluate(node => node.naturalWidth), 0);
  await (await tall.promise).fulfill(svg(300, 1200));
  await page.waitForFunction(() => document.querySelector(".stage img")?.naturalHeight === 1200);
  await page.locator(".previous").click();
  await page.waitForFunction(() => document.querySelector(".stage img")?.naturalWidth === 1600);
  assert.ok(await image.evaluate(node => node.width < node.naturalWidth));
  const play = page.waitForRequest("**/*demo.mp4");
  await page.keyboard.press("ArrowLeft");
  await play;
  await updates(".stage video");
  await page.keyboard.press("ArrowLeft");
  await page.frameLocator(".stage iframe").getByText("Hello").waitFor();
  await updates(".stage iframe");
  await page.keyboard.press("ArrowLeft");
  await updates(".stage pre .hljs-keyword");
  assert.deepEqual(requests.filter(([,range]) => range === "bytes=0-0"), [["page.html", "bytes=0-0"]]);
  const showThumb = page.waitForRequest("**/v1/files/thumb");
  await page.evaluate(() => window.dispatchEvent(new MessageEvent("message", {data:"thumb"})));
  await showThumb;
  const height = () => page.locator(".thumb").evaluate(node => node.offsetHeight);
  assert.ok(await height() > 0);
  await (await thumb.promise).fulfill(svg(1600, 400));
  await page.waitForFunction(() => document.querySelector(".thumb img")?.naturalWidth === 1600);
  const loaded = await height();
  await page.evaluate(() => window.dispatchEvent(new MessageEvent("message", {data:"update"})));
  assert.equal(await height(), loaded);
  assert.deepEqual(errors, []);
  console.log("PASS", requests, loaded);
} finally { await browser.close(); }

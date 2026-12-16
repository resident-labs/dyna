import assert from "node:assert/strict";
import { test, type TestContext } from "node:test";
import { watchConnect } from "./connect-watch.ts";

const managed = "https://machine.example", other = "https://machine.ts.net", local = "http://dyna.localhost:7790";
const pin = { machine: "machine", key: "AQ", relay: "https://relay.example", at: 1 };
const settled = () => new Promise<void>(resolve => setImmediate(resolve));

// Drive the real routes, hello and handoff requests. Pause signature verification
// independently of fetch so even an aborted probe can still return a valid result.
async function page(t: TestContext, { initial = false, draft = false, failures = [], current = managed, alternate = other }: {
  initial?: boolean; draft?: boolean; failures?: number[]; current?: string; alternate?: string;
} = {}) {
  t.mock.timers.enable({ apis: ["setTimeout", "Date"] });
  const doc = Object.assign(new EventTarget(), { hidden: false });
  const win = new EventTarget();
  const moves: string[] = [];
  const work = { draft };
  const checks: PromiseWithResolvers<boolean>[] = [];
  const probes: AbortSignal[] = [];
  const handoffs: PromiseWithResolvers<Response>[] = [];
  const loads: AbortSignal[] = [];
  const indexedDB = { open() {
    const request = { onsuccess() {}, result: { transaction() {
      const tx = { oncomplete() {}, objectStore: (name: string) => ({ get: () => ({ result: name === "pins" ? pin : {} }) }) };
      queueMicrotask(() => tx.oncomplete());
      return tx;
    } } };
    queueMicrotask(() => request.onsuccess());
    return request;
  } };
  const location = { origin: current, pathname: "/r/test", search: "?p=3", assign: (to: string) => moves.push(to) };
  const globals = { indexedDB, location, window: win, document: doc };
  const restore = Object.keys(globals).map(key => ({ key, before: Object.getOwnPropertyDescriptor(globalThis, key) }));
  for (const [key, value] of Object.entries(globals)) Object.defineProperty(globalThis, key, { configurable: true, value });
  t.mock.method(crypto.subtle, "importKey", async () => ({}));
  t.mock.method(crypto.subtle, "verify", () => {
    const check = Promise.withResolvers<boolean>();
    checks.push(check);
    return check.promise;
  });
  t.mock.method(crypto.subtle, "exportKey", async () => ({}));
  t.mock.method(crypto.subtle, "sign", async () => new ArrayBuffer(1));
  t.mock.method(globalThis, "fetch", async (path: string, options: RequestInit) => {
    if (path === "/api/connect/routes") {
      loads.push(options.signal!);
      const failure = failures.shift();
      if (failure === 0) throw new TypeError("offline");
      if (failure) return new Response(null, { status: failure });
      return Response.json({ machine: pin.machine, current, routes: initial ? [alternate, current] : [current, alternate],
        expires: new Date(Date.now() + 3_600_000).toISOString() });
    }
    if (path === "/api/connect/handoff") {
      const handoff = Promise.withResolvers<Response>();
      handoffs.push(handoff);
      return handoff.promise;
    }
    const url = new URL(path);
    probes.push(options.signal!);
    return Response.json({ ...pin, origin: url.origin, nonce: url.searchParams.get("nonce"), sig: "Ag" });
  });
  const watch = watchConnect(() => work.draft);
  t.after(() => {
    watch.stop();
    for (const { key, before } of restore) {
      if (before) Object.defineProperty(globalThis, key, before); else Reflect.deleteProperty(globalThis, key);
    }
  });
  await settled();
  const visible = (show: boolean) => { doc.hidden = !show; doc.dispatchEvent(new Event("visibilitychange")); };
  const online = () => win.dispatchEvent(new Event("online"));
  return { ...watch, visible, online, moves, checks, probes, handoffs, work, loads };
}

test("managed HTTPS never probes localhost at startup or during a prolonged outage", async t => {
  const p = await page(t, { initial: true, alternate: local });
  assert.equal(p.probes.length, 0);
  p.stream(false);
  t.mock.timers.tick(60_000);
  p.online();
  p.visible(false);
  p.visible(true);
  await settled();
  assert.equal(p.probes.length, 0);
  assert.equal(p.handoffs.length, 0);
  assert.deepEqual(p.moves, []);
});

test("a directly opened local route can still fall back to trusted HTTPS", async t => {
  const p = await page(t, { current: local, alternate: managed });
  p.stream(false);
  t.mock.timers.tick(20_000);
  await settled();
  p.checks[0].resolve(true);
  await settled();
  assert.deepEqual(p.moves, [managed + "/r/test?p=3#route=another+HTTPS+route&old=this+computer"]);
});

test("recovery retires a signed fallback even if the stream drops again before verification finishes", async t => {
  const p = await page(t);
  p.stream(false);
  t.mock.timers.tick(20_000);
  await settled();
  p.stream(true);
  p.stream(false);
  p.checks[0].resolve(true);
  await settled();
  t.mock.timers.tick(19_999);
  assert.deepEqual(p.moves, []);
  assert.equal(p.probes[0].aborted, true);
  assert.equal(p.probes.length, 1);
  t.mock.timers.tick(1);
  await settled();
  p.stop();
  p.checks[1].resolve(true);
  await settled();
  p.online();
  p.visible(true);
  p.stream(false);
  t.mock.timers.tick(60_000);
  assert.equal(p.probes[1].aborted, true);
  assert.equal(p.probes.length, 2);
  assert.deepEqual(p.moves, []);
});

test("a sustained outage retries 20 seconds after a failed check without overlapping probes", async t => {
  const p = await page(t);
  p.stream(false);
  t.mock.timers.tick(19_999);
  p.stream(false);
  assert.equal(p.probes.length, 0);
  t.mock.timers.tick(1);
  await settled();
  p.online();
  t.mock.timers.tick(45_000);
  assert.equal(p.probes.length, 1);
  p.checks[0].resolve(false);
  await settled();
  t.mock.timers.tick(19_999);
  assert.equal(p.probes.length, 1);
  assert.deepEqual(p.moves, []);
  t.mock.timers.tick(1);
  await settled();
  p.checks[1].resolve(true);
  await settled();
  p.online();
  t.mock.timers.tick(60_000);
  assert.equal(p.probes.length, 2);
  assert.deepEqual(p.moves, [other + "/r/test?p=3#route=Tailscale&old=another+HTTPS+route"]);
});

test("a quick tab switch or network change preserves the original 20-second grace", async t => {
  const p = await page(t);
  p.stream(false);
  t.mock.timers.tick(1_000);
  p.online();
  p.visible(false);
  t.mock.timers.tick(5_000);
  p.visible(true);
  t.mock.timers.tick(13_999);
  p.online();
  assert.equal(p.probes.length, 0);
  t.mock.timers.tick(1);
  assert.equal(p.probes.length, 1);
});

test("foreground and online wake only a down, visible tab and cancel the old retry", async t => {
  const p = await page(t);
  p.stream(true);
  p.online();
  p.visible(false);
  p.visible(true);
  t.mock.timers.tick(60_000);
  assert.equal(p.probes.length, 0);
  p.stream(false);
  p.visible(false);
  p.online();
  t.mock.timers.tick(60_000);
  assert.equal(p.probes.length, 0);
  p.visible(true);
  await settled();
  p.checks[0].resolve(false);
  await settled();
  t.mock.timers.tick(10_000);
  p.online();
  await settled();
  p.checks[1].resolve(false);
  await settled();
  t.mock.timers.tick(10_000);
  assert.equal(p.probes.length, 2);
  p.online();
  await settled();
  p.visible(false);
  p.checks[2].resolve(true);
  await settled();
  assert.deepEqual(p.moves, []);
  p.stream(true);
  p.visible(true);
  t.mock.timers.tick(60_000);
  assert.equal(p.probes.length, 3);
});

test("work started during fallback keeps the page in place until the draft clears", async t => {
  const p = await page(t);
  p.stream(false);
  t.mock.timers.tick(20_000);
  await settled();
  p.work.draft = true;
  p.checks[0].resolve(true);
  await settled();
  t.mock.timers.tick(20_000);
  assert.deepEqual(p.moves, []);
  assert.equal(p.probes.length, 1);
  p.work.draft = false;
  t.mock.timers.tick(20_000);
  assert.equal(p.probes.length, 2);
});

test("an existing draft skips the initial handoff", async t => {
  const p = await page(t, { initial: true, draft: true });
  p.work.draft = false;
  p.online();
  t.mock.timers.tick(60_000);
  assert.equal(p.probes.length, 0);
});

for (const action of ["draft", "stop", "recover", "continue"]) {
  test(`initial handoff checks again when its code arrives: ${action}`, async t => {
    const p = await page(t, { initial: true });
    p.stream(true);
    p.checks[0].resolve(true);
    await settled();
    if (action === "draft") p.work.draft = true;
    if (action === "stop") p.stop();
    if (action === "recover") { p.stream(false); p.stream(true); }
    p.handoffs[0].resolve(Response.json({ code: "one-time" }));
    await settled();
    if (action !== "continue") { assert.deepEqual(p.moves, []); return; }
    const url = new URL(p.moves[0]);
    const params = new URLSearchParams(url.hash.slice(1));
    assert.equal(url.origin + url.pathname, other + "/connect");
    assert.equal(params.get("handoff"), "one-time");
    assert.equal(params.get("return"), "/r/test?p=3");
  });
}

test("transient discovery failures retry and keep the current stream state", async t => {
  const p = await page(t, { failures: [0, 502], initial: true });
  p.stream(false);
  t.mock.timers.tick(1_999);
  assert.equal(p.loads.length, 1);
  t.mock.timers.tick(1);
  await settled();
  assert.equal(p.loads.length, 2);
  t.mock.timers.tick(4_000);
  await settled();
  assert.equal(p.loads.length, 3);
  assert.equal(p.probes.length, 0, "no initial handoff when the stream is already down");
  p.online();
  t.mock.timers.tick(13_999);
  assert.equal(p.probes.length, 0);
  t.mock.timers.tick(1);
  await settled();
  assert.equal(p.checks.length, 1);
});

for (const status of [401, 403, 404, 503]) {
  test(`route discovery has a bounded retry budget for HTTP ${status}`, async t => {
    const p = await page(t, { failures: Array(10).fill(status) });
    p.stream(false);
    for (let i = 0; i < 5; i++) {
      t.mock.timers.tick(60_000);
      p.online();
      await settled();
    }
    assert.equal(p.loads.length, status === 503 ? 4 : 1);
    assert.equal(p.probes.length, 0);
  });
}

test("stopping during route discovery cancels the pending retry", async t => {
  const p = await page(t, { failures: [503] });
  p.stop();
  t.mock.timers.tick(60_000);
  await settled();
  assert.equal(p.loads.length, 1);
  assert.equal(p.loads[0].aborted, true);
});

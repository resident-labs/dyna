import assert from "node:assert/strict";
import test from "node:test";
import worker, { Visual } from "./worker.mjs";

test("temporary visual links", async t => {
  const data = new Map();
  let alarm;
  const storage = {
    kv: { get: key => data.get(key), put: (key, value) => data.set(key, value) },
    setAlarm: time => alarm = time,
    deleteAll: () => data.clear(),
  };
  const visual = new Visual({ storage, id: "a".repeat(64) });
  const env = {
    SHARE_TOKEN: "test",
    LINKS: { getByName: () => visual, idFromString: id => id, get: () => visual },
  };
  const fetch = (path, init) => worker.fetch(new Request("https://example.com" + path, init), env);
  const address = "/manage/" + "b".repeat(64);
  const headers = { Authorization: "Bearer test" };
  const body = "x".repeat(1024 ** 2 - 1) + "🍋";
  const create = hours => fetch(`${address}?hours=${hours}`, { method: "PUT", headers, body });
  const revoke = path => fetch(address, { method: "DELETE", headers: { ...headers, "X-Visual-Link": path } });
  for (const method of ["GET", "PUT", "DELETE"]) assert.equal((await fetch(address, { method })).status, 404);
  assert.equal((await create(2)).status, 400);
  const now = Date.now();
  t.mock.method(Date, "now", () => now);
  const first = await (await create(24)).json();
  assert.equal(alarm, now + 86400000);
  assert.equal(first.expires, alarm);
  assert.deepEqual(await (await create(1)).json(), first);
  assert.deepEqual(await (await fetch(address, { headers })).json(), first);
  const view = await fetch(first.path);
  assert.equal(view.headers.get("Cache-Control"), "no-store");
  assert.equal(view.headers.get("Referrer-Policy"), "no-referrer");
  assert.match(view.headers.get("Content-Security-Policy"), /sandbox allow-scripts/);
  assert.doesNotMatch(view.headers.get("Content-Security-Policy"), /allow-same-origin/);
  assert.equal(await view.text(), body);
  await revoke(first.path);
  assert.equal((await fetch(first.path)).status, 404);
  const second = await (await create(168)).json();
  assert.notEqual(first.path, second.path);
  assert.equal((await fetch(first.path)).status, 404);
  await revoke(first.path); // stale tab cannot revoke a newer publication
  await visual.alarm();
  assert.equal((await fetch(second.path)).status, 200);
  Date.now.mock.mockImplementation(() => now + 7 * 86400000);
  assert.equal((await fetch(second.path)).status, 404);
  await visual.alarm();
  assert.equal(data.size, 0);
});

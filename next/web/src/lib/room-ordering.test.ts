import { test } from "node:test";
import assert from "node:assert/strict";
import { RoomStore } from "./room.svelte.ts";
import { stream, type EventConnection } from "./stream.ts";

for (const failList of [false, true]) test(`snapshot-to-subscription gap, initial run list failure=${failList}`, async () => {
  const original = globalThis.fetch;
  let feedRead = 0, dmRead = 2, listCalls = 0;
  const sources: EventConnection[] = [];
  const hellos: ((event: MessageEvent<string>) => void)[] = [];
  let reconnect = () => {};
  const session = () => ({ id: "s", name: "Agent", profile: "p", boxState: "ready", lastRead: dmRead, startedAt: "" });
  const usage = { model: "", inputTokens: 0, outputTokens: 0, cacheReadTokens: 0, cacheWriteTokens: 0 };
  const run = { run: "wr", room: "r", session: "s", name: "Run", profiles: [], version: 1, state: "running", queued: 0, running: 1, done: 0, failed: 0, usage, started: "" };
  globalThis.fetch = (async input => {
    const method = String(input).split("/").at(-1);
    let body: unknown = {};
    if (method === "session.list") body = { sessions: [session()], seq: 10 };
    if (method === "room.list") body = { rooms: [{ id: "r", lastRead: feedRead }] };
    if (method === "workflow.list") {
      listCalls++;
      if (listCalls === 1 && failList) return new Response("temporary failure", { status: 503 });
      body = { runs: [run] };
    }
    return new Response(JSON.stringify(body));
  }) as typeof fetch;
  const connect: typeof stream = (room, after, apply, _factory, _schedule, opened) => stream(room, after, apply, () => {
    // The positions and a workflow change after startup snapshots, before the room stream subscribes.
    // Neither change is replayed. An early workflow.list would still show the stopped run as active.
    feedRead = 5; dmRead = 4;
    run.state = "stopped"; run.running = 0;
    const source: EventConnection = { onmessage: null, onerror: null, addEventListener(_, cb) { hellos.push(cb); }, close() {} };
    sources.push(source); return source;
  }, cb => { reconnect = cb; return () => {}; }, opened);
  const room = new RoomStore("r", connect);
  try {
    await room.open();
    assert.equal(room.ready, true);
    assert.equal(listCalls, 0, "wait for the subscription before sampling live workflows");
    hellos[0](new MessageEvent("hello", { data: '{"build":"b"}' }));
    await room.rereading; await room.waitingRead;
    await new Promise(resolve => setTimeout(resolve, 0));
    // A failed list leaves the strip empty until the stream reconnects.
    assert.equal(room.runs.size, failList ? 0 : 1);
    assert.equal(room.runs.get("wr")?.state, failList ? undefined : "stopped");
    assert.equal(listCalls, 1, "the first hello reads workflows once");
    assert.equal(room.readAt({ kind: "feed" }), 5);
    assert.equal(room.readAt({ kind: "dm", session: "s" }), 4);
    sources[0].onerror?.(new Event("error")); reconnect();
    hellos[1](new MessageEvent("hello", { data: '{"build":"b"}' }));
    await room.rereading; await room.waitingRead;
    assert.equal(room.readAt({ kind: "feed" }), 5);
    assert.equal(room.readAt({ kind: "dm", session: "s" }), 4);
    assert.equal(room.runs.get("wr")?.state, "stopped");
    assert.equal(listCalls, 2);
    room.close(); const calls = listCalls;
    hellos[1](new MessageEvent("hello", { data: '{"build":"b"}' }));
    await Promise.resolve(); assert.equal(listCalls, calls);
  } finally { room.close(); globalThis.fetch = original; }
});

for (const olderFirst of [true, false]) test(`overlapping workflow snapshots keep the newer progress, older response first=${olderFirst}`, async () => {
  const original = globalThis.fetch;
  const requests: ((response: Response) => void)[] = [];
  globalThis.fetch = () => new Promise(resolve => requests.push(resolve));
  const room = new RoomStore("r");
  try {
    const reads = [room.readRuns(), room.readRuns()];
    assert.equal(requests.length, 2, "a subscribed read must not reuse an earlier in-flight response");
    for (const index of olderFirst ? [0, 1] : [1, 0]) {
      requests[index](Response.json({ runs: [{ run: "wr", session: "s", room: "r", version: 1, state: "running", running: 2, done: index ? 7 : 4 }] }));
      await reads[index];
    }
    assert.equal(room.runs.get("wr")?.done, 7);
  } finally { room.close(); globalThis.fetch = original; }
});

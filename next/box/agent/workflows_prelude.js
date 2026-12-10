(function (callHost, sendHost, argsText, inboxSlots) {
  // The script API of a workflows v2 run, built inside the script's own VM. The box agent owns the agents, commands and inbox:
  // callHost asks it for one and resolves with its reply, and sendHost hands it a line that has no reply.
  //
  // A call's item, lane and phase come from where the script made it. A pipeline stage that calls agent() or exec() before its
  // first await gets its item's; a call made later, while several items run at once, takes them from its options and phase().
  // With one item in flight (a for await loop, or a pipeline with one item running) every call is that item's.
  let phase = "";
  let current = null; // {item, lane, phase} while a stage runs synchronously
  const inFlight = new Map(); // inbox item ID -> {item, lane}
  const where = () => current ?? (inFlight.size === 1 ? inFlight.values().next().value : null);

  const fail = (reply) =>
    Object.assign(new Error(reply.error), { label: reply.label, reason: reply.error, rawText: reply.rawText });
  const call = async (message) => {
    const reply = await callHost(message);
    if (reply.error === undefined) return reply.value;
    throw fail(reply);
  };
  // A node's label, phase and lane are for the graph, so they leave the options before the box hashes them.
  const node = (op, payload, opts) => {
    const at = where();
    const { label, phase: ownPhase, lane, ...rest } = opts ?? {};
    return call({
      op,
      payload,
      opts: rest,
      label: label === undefined ? "" : String(label),
      phase: ownPhase !== undefined ? String(ownPhase) : (at?.phase ?? phase),
      lane: lane !== undefined && lane !== null ? String(lane) : (at?.lane ?? ""),
      item: at?.item ?? "",
    });
  };

  let lines = Promise.resolve();
  const emit = (message) => {
    lines = lines.then(() => sendHost(message));
  };
  const reasonOf = (error) => error?.reason ?? (String(error?.message ?? error) || "the script threw");
  const failed = (error) => ({ failed: true, label: error?.label, reason: reasonOf(error), rawText: error?.rawText });
  const log = (...values) => {
    const line = values.map((value) => {
      if (typeof value !== "object" || value === null || value instanceof Error) return String(value);
      try {
        return JSON.stringify(value, (_, inner) => (typeof inner === "bigint" ? String(inner) : inner));
      } catch {
        return String(value);
      }
    });
    emit({ op: "log", payload: line.join(" ") });
  };

  // Inbox items, as the script sees them. The box returns the run's taken items first when the script starts, then one waiting
  // item at a time, and waits while there are none.
  const buffered = [];
  const take = async () => {
    while (buffered.length === 0) buffered.push(...(await call({ op: "take" })));
    const item = buffered.shift();
    return { ...item, data: item.data === undefined ? undefined : item.data, at: item.created };
  };
  const end = (item, state, stage, reason) => {
    inFlight.delete(item.id);
    return call({ op: "item_end", payload: { item: item.id, state, stage: stage ?? "", reason: reason ?? "" } });
  };
  let inboxUsed = false;
  const inbox = () => {
    if (!inboxSlots) throw new Error("inbox() needs meta.inbox: true, which makes the run persistent and gives it an inbox");
    if (inboxUsed) throw new Error("inbox() is read once in a run: one pipeline or one for await loop takes its items");
    inboxUsed = true;
    let open = null; // a for await loop's item, which ends when the loop asks for the next
    return {
      inbox: true,
      [Symbol.asyncIterator]() {
        return {
          next: async () => {
            if (open) await end(open, "done");
            open = await take();
            inFlight.set(open.id, { item: open.id, lane: open.key || open.id });
            return { value: open, done: false };
          },
          return: async () => {
            if (open) await end(open, "done");
            open = null;
            return { value: undefined, done: true };
          },
        };
      },
    };
  };

  const stageName = (stage, s) => (stage.name && stage.name !== "anonymous" ? stage.name : `Stage ${s + 1}`);
  // runStage calls one stage with its place set for the calls it makes before its first await.
  const runStage = (stage, place, args) => {
    current = place;
    try {
      return stage(...args);
    } finally {
      current = null;
    }
  };
  const chain = async (stages, item, index, laneOf, itemID) => {
    let value = item;
    for (let s = 0; s < stages.length; s++) {
      const place = { item: itemID, lane: laneOf, phase: stageName(stages[s], s) };
      try {
        value = await runStage(stages[s], place, [value, item, index]);
      } catch (error) {
        throw Object.assign(failed(error), { stage: place.phase });
      }
    }
    return value;
  };

  const notIn = (name, instead) => () => {
    throw new Error(`workflows v2 has no ${name}; ${instead} (skill dyna-workflows)`);
  };

  const api = {
    args: JSON.parse(argsText),
    phase: (title) => {
      phase = String(title);
    },
    log,
    console: { log, info: log, warn: log, error: log },
    status: (text) => emit({ op: "status", payload: String(text) }),
    agent: (prompt, opts) => node("agent", String(prompt), opts),
    exec: (command, opts) => node("exec", command, opts),
    post: (text, opts) => {
      const { data, paths, ...rest } = opts ?? {};
      if (Object.keys(rest).length) return Promise.reject(new Error("post takes {data, paths} as options"));
      const at = where();
      return call({ op: "post", payload: { text: String(text), data: data === undefined ? undefined : JSON.parse(JSON.stringify(data)), paths: paths ?? [] }, item: at?.item ?? "" });
    },
    inbox,
    parallel: (thunks) =>
      Promise.all(
        thunks.map(async (thunk) => {
          try {
            return await thunk();
          } catch (error) {
            return failed(error);
          }
        }),
      ),
    pipeline: async (items, ...stages) => {
      if (items?.inbox === true) {
        const running = new Set();
        let index = 0;
        for (;;) {
          while (running.size >= inboxSlots) await Promise.race(running);
          const item = await take();
          const lane = item.key || item.id;
          inFlight.set(item.id, { item: item.id, lane });
          const done = chain(stages, item, index++, lane, item.id).then(
            () => end(item, "done"),
            (error) => end(item, "failed", error.stage, error.reason),
          );
          const tracked = done.then(
            () => running.delete(tracked),
            (error) => {
              running.delete(tracked);
              log(`item ${item.id}: ${reasonOf(error)}`);
            },
          );
          running.add(tracked);
        }
      }
      if (!Array.isArray(items)) throw new Error("pipeline takes an array or inbox()");
      return Promise.all(
        items.map((item, i) => {
          const lane = item !== null && typeof item === "object" && item.key !== undefined ? String(item.key) : String(i);
          return chain(stages, item, i, lane, "").catch((error) => error);
        }),
      );
    },
    run: notIn("run()", "exec() runs a command, and a workflow run starts with dyna workflow2 run"),
    merge: notIn("merge()", "an agent or the owner merges branches with git"),
    serve: notIn("serve()", "use meta.inbox and inbox()"),
    workflow: notIn("workflow()", "call the other script's steps from this one"),
    state: { get: notIn("state", "keep state in files or a named agent"), set: notIn("state", "keep state in files or a named agent") },
  };

  // run starts the script and answers how it ended: with its result as JSON text, or with a failure.
  return async (script) => {
    try {
      const text = JSON.stringify((await script(api)) ?? null);
      if (text === undefined) throw new Error("the script returned a value that JSON cannot hold");
      return { value: text };
    } catch (error) {
      const report = String(error?.label ? error.message : error?.stack ? error + "\n" + error.stack : error) || "the script threw";
      return { failure: { reason: reasonOf(error), report, step: error?.label ?? "", rawText: error?.rawText } };
    } finally {
      await lines;
    }
  };
})

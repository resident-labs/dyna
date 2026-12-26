(host, emit, names, saved, limit, session) => async script => {
  // Output leaves in order, and the script's outcome waits for it.
  let sent = Promise.resolve();
  const send = item => { sent = sent.then(() => emit(item)); };
  const show = value => value instanceof Error ? `${value.name}: ${value.message}`
    : typeof value === "string" ? value : JSON.stringify(value) ?? String(value);
  const text = (...values) => send({ kind: "text", text: values.map(show).join(" ") });

  const distance = (a, b) => {
    let row = Array.from({ length: b.length + 1 }, (_, i) => i);
    for (let i = 1; i <= a.length; i++) {
      const next = [i];
      for (let j = 1; j <= b.length; j++) next[j] = Math.min(row[j] + 1, next[j - 1] + 1, row[j - 1] + (a[i - 1] === b[j - 1] ? 0 : 1));
      row = next;
    }
    return row[b.length];
  };
  const closest = wanted => names.map(({ name }) => [distance(wanted.toLowerCase(), name.toLowerCase()), name])
    .sort(([a], [b]) => a - b).slice(0, 3).map(([, name]) => name).join(", ");
  const guard = (object, path) => new Proxy(object, {
    get(target, key) {
      if (typeof key !== "string" || key in target || key === "then" || key === "toJSON") return target[key];
      throw new TypeError(`${path}.${key} does not exist. Closest: ${closest(`${path}.${key}`)}. ALL_TOOLS lists every name.`);
    },
  });
  const roots = { tools: {}, dyna: {}, mcp: {} };
  for (const { name } of names) {
    const path = name.split(".");
    const last = path.pop();
    let at = roots;
    for (const part of path) at = at[part] ??= {};
    at[last] = (args, ...more) => host({ name, args: more.length ? [args, ...more] : args });
  }
  const guarded = (node, path) => {
    for (const [key, child] of Object.entries(node)) {
      node[key] = guarded(child, path + "." + key);
    }
    return guard(node, path);
  };

  const size = () => Object.entries(saved).reduce((sum, [key, value]) => sum + key.length + JSON.stringify(value).length, 0);
  const store = (key, value) => {
    if (typeof key !== "string") throw new TypeError("store(key, value): key must be a string");
    const before = saved[key];
    if (value === undefined) delete saved[key];
    else {
      const json = JSON.stringify(value);
      if (json === undefined) throw new TypeError(`store(${JSON.stringify(key)}): the value can't be written as JSON`);
      saved[key] = JSON.parse(json);
      const total = size();
      if (total > limit) {
        if (before === undefined) delete saved[key]; else saved[key] = before;
        throw new RangeError(`store keeps ${limit} characters in total, and this would make it ${total}. Write large data to a file, or free a key with store(key, undefined).`);
      }
    }
    send({ kind: "store", key, value: saved[key] ?? null, remove: value === undefined });
  };
  const load = key => Object.hasOwn(saved, key) ? JSON.parse(JSON.stringify(saved[key])) : undefined;

  const stop = {};
  let failure = null;
  try {
    const returned = await script({
      tools: guarded(roots.tools, "tools"), dyna: guarded(roots.dyna, "dyna"), mcp: guarded(roots.mcp, "mcp"),
      ALL_TOOLS: names, text,
      // A workflow agent's script ends with its call, so it has nothing to notify of, and files do for what it keeps.
      // Left out here, they also hide the sandbox's own.
      ...(session ? { store, load, notify: value => send({ kind: "notify", text: show(value) }) } : {}),
      image: value => send({ kind: "image", image: value }),
      clock: guard({ now: () => Date.now(), sleep: ms => host({ name: "clock.sleep", args: { ms } }) }, "clock"),
      console: { log: text, info: text, warn: text, error: text, debug: text },
      exit: () => { throw stop; },
    });
    if (returned !== undefined) text(returned);
  } catch (error) {
    if (error !== stop) {
      const line = error instanceof Error && /script[^\n]*?:(\d+)/.exec(error.stack ?? "");
      failure = show(error) + (line ? ` (line ${line[1]})` : "");
    }
  }
  await sent;
  return failure;
}

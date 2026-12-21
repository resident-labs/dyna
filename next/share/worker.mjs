// The management address is the source digest. Only the opaque object ID and a
// fresh capability for this publication appear in the public URL.
const missing = () => new Response("This link is unavailable.", { status: 404, headers: { "Cache-Control": "no-store" } });

export default {
  fetch(request, env) {
    const { pathname } = new URL(request.url);
    const view = /^\/([a-f0-9]{64})\/([a-f0-9-]{36})$/.exec(pathname);
    if (view && request.method === "GET") {
      let id;
      // IDs from other namespaces are invalid even when the length matches.
      try { id = env.LINKS.idFromString(view[1]); } catch { return missing(); }
      return env.LINKS.get(id).fetch(request);
    }
    if (!env.SHARE_TOKEN || request.headers.get("Authorization") !== `Bearer ${env.SHARE_TOKEN}`) return missing();
    const manage = /^\/manage\/([a-f0-9]{64})$/.exec(pathname);
    if (!manage || !["GET", "PUT", "DELETE"].includes(request.method)) return missing();
    return env.LINKS.getByName(manage[1]).fetch(request);
  },
};

export class Visual {
  constructor(ctx) { this.storage = ctx.storage; this.id = ctx.id; }

  async fetch(request) {
    const url = new URL(request.url);
    const kv = this.storage.kv;
    // Read the body before checking state. No await separates checking the
    // current link and storing a new one, even for simultaneous creates.
    const body = request.method === "PUT" ? await request.arrayBuffer() : null;
    const current = kv.get("link");
    const active = current && current.expires > Date.now();
    if (!url.pathname.startsWith("/manage/")) {
      if (!active || url.pathname !== current.path) return missing();
      const chunks = Array.from({ length: current.count }, (_, i) => kv.get(String(i)));
      return new Response(new Blob(chunks), { headers: {
        "Content-Type": "text/html; charset=utf-8",
        "Content-Security-Policy": "sandbox allow-scripts allow-forms allow-downloads allow-modals; frame-ancestors 'none'",
        "Cache-Control": "no-store",
        "Referrer-Policy": "no-referrer",
        "Cross-Origin-Opener-Policy": "same-origin",
        "X-Content-Type-Options": "nosniff",
        "X-Robots-Tag": "noindex, nofollow, noarchive",
      } });
    }
    if (request.method === "DELETE") {
      if (current && request.headers.get("X-Visual-Link") === current.path) await this.storage.deleteAll();
      else if (active) return Response.json(current);
      return Response.json({});
    }
    if (active) return Response.json(current);
    if (!body) return Response.json({});
    const hours = Number(url.searchParams.get("hours"));
    if (![1, 24, 168].includes(hours) || !body.byteLength || body.byteLength > 26 * 1024 ** 2) return new Response(null, { status: 400 });
    // SQLite-backed objects have a 2 MiB row limit. Keep binary chunks intact
    // even if a UTF-8 code point spans two of them.
    const size = 1024 ** 2;
    const link = { path: `/${this.id}/${crypto.randomUUID()}`, expires: Date.now() + hours * 3600000, count: Math.ceil(body.byteLength / size) };
    for (let i = 0; i < link.count; i++) kv.put(String(i), body.slice(i * size, (i + 1) * size));
    kv.put("link", link);
    await this.storage.setAlarm(link.expires);
    return Response.json(link);
  }

  async alarm() {
    const link = this.storage.kv.get("link");
    if (link && link.expires <= Date.now()) await this.storage.deleteAll();
  }
}

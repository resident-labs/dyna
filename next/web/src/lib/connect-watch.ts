import { allowedOrigin, deviceKey, getPin, hello, proof, verifyHello, type Pin } from "./connect.ts";
import { isLoopback } from "./devices.ts";

interface Routes { machine: string; current: string; routes: string[]; expires: string }
export function parseRoutes(value: unknown): Routes | undefined {
  if (typeof value !== "object" || value === null || !("machine" in value) || typeof value.machine !== "string" ||
    !("current" in value) || typeof value.current !== "string" || !("expires" in value) || typeof value.expires !== "string" ||
    !("routes" in value) || !Array.isArray(value.routes) || !value.routes.every((route: unknown) => typeof route === "string")) return;
  return { machine: value.machine, current: value.current, expires: value.expires, routes: value.routes.filter(allowedOrigin) };
}
async function post(path: string, body: object, signal?: AbortSignal): Promise<Response> {
  return fetch(path, { signal, method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-Dyna": "1" }, body: JSON.stringify(body) });
}

// API calls and the timer share one proof-bound cookie rotation.
let renewalVersion = 0;
export const connectVersion = () => renewalVersion;
let renewing: Promise<Response | undefined> | undefined;
export function renewConnect(): Promise<Response | undefined> {
  return renewing ??= (async () => {
    const controller = new AbortController();
    let expire!: () => void;
    const expired = new Promise<undefined>(resolve => { expire = () => resolve(undefined); });
    const timer = setTimeout(() => { controller.abort(); expire(); }, 10_000);
    try {
      // Race the entire operation, including key access. A stuck local key store
      // must not retain the shared in-flight renewal forever either.
      return await Promise.race([expired, (async () => post("/api/connect/renew", {
        proof: await proof(await deviceKey(), "/api/connect/renew"),
      }, controller.signal))()]);
    } finally { clearTimeout(timer); }
  })().then(response => {
    if (response?.ok) renewalVersion++;
    if (typeof window !== "undefined") window.dispatchEvent(new CustomEvent("connect-renewal", { detail: response?.ok ? "ready" : response?.status === 429 ? "wait" : response?.status === 401 || response?.status === 403 ? "ended" : "unavailable" }));
    return response;
  }).catch(() => {
    if (typeof window !== "undefined") window.dispatchEvent(new CustomEvent("connect-renewal", { detail: "unavailable" }));
    return undefined;
  }).finally(() => { renewing = undefined; });
}

export type Renewal = "retry" | "ended" | "unavailable" | "wait";
// A generation prevents delayed refusals from rotating an already renewed cookie.
export async function recoverConnect(response: Response, sentVersion: number): Promise<Renewal | undefined> {
  if (response.status !== 401) return;
  const body: unknown = await response.clone().json().catch(() => undefined);
  if (typeof body !== "object" || body === null || !("code" in body)) return;
  if (body.code === "connect-ended") return "ended";
  if (body.code !== "renew") return;
  if (sentVersion < renewalVersion) return "retry";
  const renewal = await renewConnect();
  return renewal?.ok ? "retry" : renewal?.status === 401 || renewal?.status === 403 ? "ended" : renewal?.status === 429 ? "wait" : "unavailable";
}

interface ConnectWatch { stream(up: boolean): void; stop(): void }

// Only a private routes response proves this is a Connect session. Retry a
// dropped request or a transient gateway error, never a normal sign-in refusal.
export function watchConnect(hasWork: () => boolean): ConnectWatch {
  const discovery = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  let attempts = 0;
  let lostAt: number | undefined;
  let session: ConnectWatch | undefined;
  async function load() {
    const signal = AbortSignal.any([discovery.signal, AbortSignal.timeout(10_000)]);
    const response = await post("/api/connect/routes", {}, signal).catch(() => undefined);
    if (response && !response.ok && response.status < 500 && response.status !== 408 && response.status !== 429) return;
    const body: unknown = response?.ok ? await response.json().catch(() => undefined) : undefined;
    if (discovery.signal.aborted) return;
    if (body === undefined) {
      if (attempts < 3) timer = setTimeout(start, 2_000 * 2 ** attempts++);
      return;
    }
    const data = parseRoutes(body);
    if (!data || data.current !== location.origin) return;
    const pin = await getPin(data.machine);
    if (pin && !discovery.signal.aborted) session = watchSession(data, pin, hasWork, lostAt);
  }
  function start() { void load().catch(() => {}); }
  start();
  return {
    stream(up) {
      if (session) session.stream(up);
      else if (up) lostAt = undefined;
      else lostAt ??= Date.now();
    },
    stop() { discovery.abort(); clearTimeout(timer); session?.stop(); },
  };
}

function watchSession(data: Routes, pin: Pin, hasWork: () => boolean, lostAt: number | undefined): ConnectWatch {
  let stopped = false;
  let renewTimer: ReturnType<typeof setTimeout>, lostTimer: ReturnType<typeof setTimeout> | undefined;
  let probe: AbortController | undefined;
  let expires = Date.parse(data.expires);
  async function renew() {
    if (stopped) return;
    const response = await renewConnect();
    if (stopped) return;
    if (response?.status === 401 || response?.status === 403) { window.dispatchEvent(new Event("connect-ended")); return; }
    if (response?.ok) {
      const value: unknown = await response.json();
      if (typeof value === "object" && value !== null && "expires" in value && typeof value.expires === "string") expires = Date.parse(value.expires);
    }
    arm(response?.ok ? Math.max(expires - Date.now() - 120_000, 30_000) : 30_000);
  }
  function arm(delay: number) { clearTimeout(renewTimer); if (!stopped) renewTimer = setTimeout(() => void renew(), delay); }
  async function trusted(origin: string, signal: AbortSignal): Promise<boolean> {
    try {
      const greeting = await hello(origin, signal);
      return !!greeting && greeting.machine === pin.machine && greeting.relay === pin.relay && greeting.key === pin.key && await verifyHello(greeting, pin.key);
    } catch { return false; }
  }
  async function find(routes: string[], signal: AbortSignal) {
    const results = await Promise.all(routes.map(route => trusted(route, signal)));
    return routes.find((_, index) => results[index]);
  }
  function label(target: string): string {
    const host = new URL(target).hostname;
    if (isLoopback(host)) return "this computer";
    if (host.endsWith(".ts.net")) return "Tailscale";
    return "another HTTPS route";
  }
  // Loopback belongs to the browser's computer, not necessarily the remote engine.
  const routes = isLoopback(new URL(data.current).hostname) ? data.routes : data.routes.filter(route => !isLoopback(new URL(route).hostname));
  // A better route gets one chance at startup. An outage, hiding the page or
  // stopping the watch retires that attempt, even if its handoff is underway.
  async function move() {
    const here = routes.indexOf(data.current);
    if (here <= 0 || document.hidden || hasWork()) return;
    probe = new AbortController();
    const { signal } = probe;
    const target = await find(routes.slice(0, here), signal);
    if (!target || signal.aborted || hasWork()) return;
    const path = "/api/connect/handoff";
    const signed = await proof(await deviceKey(), path);
    if (signal.aborted || hasWork()) return;
    const result = await post(path, { target, proof: signed }, signal);
    if (!result.ok) return;
    const body: unknown = await result.json();
    if (typeof body !== "object" || body === null || !("code" in body) || typeof body.code !== "string") return;
    if (signal.aborted || hasWork()) return;
    const fragment = new URLSearchParams({ handoff: body.code, mid: pin.machine, mk: pin.key, relay: pin.relay, route: label(target), name: pin.name ?? "this machine", return: location.pathname + location.search });
    location.assign(target + "/connect#" + fragment);
  }
  const alternatives = routes.filter(route => route !== data.current);
  function cancel() {
    clearTimeout(lostTimer);
    probe?.abort();
    probe = undefined;
  }
  async function fallback() {
    if (stopped || lostAt === undefined || probe || document.hidden || !alternatives.length) return;
    clearTimeout(lostTimer);
    // A wake can skip the wait between retries, but the original route always
    // gets 20 seconds to recover. Time spent hidden or discovering routes counts.
    const remaining = lostAt + 20_000 - Date.now();
    if (remaining > 0) { lostTimer = setTimeout(fallback, remaining); return; }
    probe = new AbortController();
    const { signal } = probe;
    const target = hasWork() ? undefined : await find(alternatives, signal);
    // The stream may have recovered and dropped again during verification.
    if (signal.aborted) return;
    if (target && !hasWork()) {
      location.assign(target + location.pathname + location.search + "#" + new URLSearchParams({ route: label(target), old: label(data.current) }));
      return;
    }
    probe = undefined;
    lostTimer = setTimeout(fallback, 20_000);
  }
  function visibility() { if (document.hidden) cancel(); else void fallback(); }
  document.addEventListener("visibilitychange", visibility);
  window.addEventListener("online", fallback);
  arm(Math.max(expires - Date.now() - 120_000, 1000));
  if (lostAt === undefined) void move().catch(() => {}); else void fallback();
  return {
    stream(up) {
      if (stopped || (lostAt === undefined) === up) return;
      cancel();
      lostAt = up ? undefined : Date.now();
      if (!up) void fallback();
    },
    stop() {
      stopped = true;
      cancel();
      clearTimeout(renewTimer);
      document.removeEventListener("visibilitychange", visibility);
      window.removeEventListener("online", fallback);
    },
  };
}

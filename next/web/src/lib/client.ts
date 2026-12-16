import { connectVersion, recoverConnect } from "./connect-watch.ts";
import type { Attachment, Error as ContractError, MethodMap } from "./contract.gen.ts";

export class APIError extends Error {
  readonly detail: Omit<ContractError, "code"> & { code: ContractError["code"] | "renew" | "renew-wait" | "connect-unavailable" | "connect-ended" };
  constructor(detail: APIError["detail"]) {
    super(detail.message);
    this.detail = detail;
    this.name = "APIError";
  }
}

// Network failures and non-JSON answers (such as a proxy's HTML 502) become one typed error. The web server refuses a
// missing or ended sign-in with a plain-text 403 before the API sees the call, so that becomes forbidden.
const unavailable = () => new APIError({ code: "unavailable", message: "The engine is not reachable." });
export class SignedOut extends APIError {}
const signedOut = () => new SignedOut({ code: "forbidden", message: "You are signed out." });

// Why the page cannot show rooms, from a call's typed error; other errors belong to the view that made the call.
export type Blocked = "renew-wait" | "signed-out" | "unreachable" | "sign-in-unavailable";
export const blockedBy = (error: unknown): Blocked | undefined => !(error instanceof APIError) ? undefined
  : ["forbidden", "connect-ended"].includes(error.detail.code) ? "signed-out" : error.detail.code === "renew-wait" ? "renew-wait" : error.detail.code === "connect-unavailable" ? "sign-in-unavailable" : error.detail.code === "unavailable" ? "unreachable" : undefined;
// The wait before the next automatic try while the engine is not reachable: 1 s, doubling to at most 30 s.
export const retryDelay = (attempt: number) => Math.min(30_000, 1000 * 2 ** attempt);

// /v1/pair sets this browser's device cookie, so it answers by status: 403 for a wrong code, 410 with no live code.
export type PairResult = "paired" | "wrong" | "ended" | "unreachable";
export async function redeemPair(code: string, name: string): Promise<PairResult> {
  const response = await fetch("/v1/pair", {
    method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ code, name }),
  }).catch(() => undefined);
  return response?.ok ? "paired" : response?.status === 410 ? "ended" : response?.status === 403 ? "wrong" : "unreachable";
}

// Reads that change nothing. Identical ones in flight at once share one request, as a page opening asks for the same lists
// from several components; each caller gets its own copy of the answer, so no caller sees another's changes.
// workflow.list needs a fresh snapshot: an earlier request could predate the room subscription or a live update.
const sharedReads = new Set<string>(["room.list", "session.list", "profile.list", "host.list", "session.account", "session.responsibilities", "box.stats", "device.scopes", "op.list", "pr.list", "goal.list", "question.list", "subscription.list", "service.list", "conversation.read", "events.list", "transcript.read"]);
const inFlight = new Map<string, Promise<unknown>>();

// Send clears the draft and Retry clears the failed row. Hold automatic navigation
// until the post settles, including any Connect renewal and replay.
let pendingPosts = 0;
export const hasPendingPosts = () => pendingPosts > 0;

export async function call<M extends keyof MethodMap>(
  method: M, request: MethodMap[M]["request"],
): Promise<MethodMap[M]["response"]> {
  if (method === "post") {
    pendingPosts++;
    return send(method, request).finally(() => { pendingPosts--; });
  }
  if (!sharedReads.has(method)) return send(method, request);
  const key = `${method} ${JSON.stringify(request)}`;
  let shared = inFlight.get(key);
  if (!shared) {
    shared = send(method, request).finally(() => inFlight.delete(key));
    inFlight.set(key, shared);
  }
  return structuredClone(await shared) as MethodMap[M]["response"];
}

async function send<M extends keyof MethodMap>(
  method: M, request: MethodMap[M]["request"], renewed = false,
): Promise<MethodMap[M]["response"]> {
  const version = connectVersion();
  const response = await fetch(`/v1/${method}`, {
    method: "POST", credentials: "same-origin",
    headers: { "Content-Type": "application/json" }, body: JSON.stringify(request),
  }).catch(() => { throw unavailable(); });
  if (!renewed) {
    const recovery = await recoverConnect(response, version);
    if (recovery === "retry") return send(method, request, true);
    if (recovery === "ended") throw signedOut();
    if (recovery) throw new APIError({ code: recovery === "wait" ? "renew-wait" : "connect-unavailable", message: "Sign-in renewal is pending." });
  }
  const body: unknown = await response.json().catch(() => { throw response.status === 403 ? signedOut() : unavailable(); });
  // The engine answers with the contract's JSON: an Error when the status is not OK,
  // else the method's response. Callers that read events check them with decodeEvent.
  if (!response.ok) {
    const detail = body as APIError["detail"];
    if (detail.code === "renew" || detail.code === "connect-ended") throw signedOut();
    throw new APIError(detail);
  }
  return body as MethodMap[M]["response"];
}

// Stores one file in a room; the answer is the Attachment a post carries. The engine answers a
// failed upload with plain text, so any failure is the one typed error.
export async function upload(file: File, room: string, renewed = false): Promise<Attachment> {
  const version = connectVersion();
  const response = await fetch(`/v1/files?name=${encodeURIComponent(file.name)}&room=${encodeURIComponent(room)}`, {
    method: "POST", credentials: "same-origin", headers: { "Content-Type": file.type || "application/octet-stream" }, body: file,
  }).catch(() => { throw unavailable(); });
  if (!renewed) {
    const recovery = await recoverConnect(response, version);
    if (recovery === "retry") return upload(file, room, true);
    if (recovery === "ended") throw signedOut();
    if (recovery) throw new APIError({ code: recovery === "wait" ? "renew-wait" : "connect-unavailable", message: "Sign-in renewal is pending." });
  }
  if (response.status === 401 || response.status === 403) throw signedOut();
  if (!response.ok) throw unavailable();
  // The engine's own JSON, as in call.
  return await response.json().catch(() => { throw unavailable(); }) as Attachment;
}

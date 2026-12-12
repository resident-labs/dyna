import { parsedJson } from "../json.ts";
import type { PostCreated, TranscriptItem, Usage, Workflow2Item, Workflow2Node, Workflow2NodeState, Workflow2Run, Workflow2State } from "../contract.gen.ts";

// Workflows as the web shows them: chips in the strip under the composer, a run's graph at /r/<room>/w/<run>, and a node's
// drawer. Runs live in their owner's box; the room lists them through workflow.list and keeps them current with
// workflow.changed. An open graph also takes workflow.node and workflow.item.

export const graphRoute = /^\/r\/([^/]+)\/w\/([^/]+)\/?$/;
export const graphPath = (room: string, run: string): string => `/r/${encodeURIComponent(room)}/w/${encodeURIComponent(run)}`;

// A workflow writes to its own session. Labels can repeat across lanes, so link by the full key.
export function workflowLink(room: string, { source, via }: Pick<PostCreated, "source" | "via">) {
  if (source || !via?.run) return;
  const href = graphPath(room, via.run) + (via.node ? `?node=${encodeURIComponent(via.node)}` : "");
  return { href, name: via.name, label: [via.name, via.label].filter(Boolean).join(" › ") };
}

// A live run is running, or idle: a persistent run waiting on an empty inbox. Both stay in the strip.
export const live = (run: Pick<Workflow2Run, "state">): boolean => run.state === "running" || run.state === "idle";
export const nodeCount = (run: Pick<Workflow2Run, "queued" | "running" | "done" | "failed">): number => run.queued + run.running + run.done + run.failed;

const DAY = 24 * 60 * 60 * 1000;

// The strip's runs. A session's page: that session's runs. The room's feed: every live run in the room, and root's ended ones
// too. Live runs lead, newest first, then ended ones, the latest to end first. Runs that ended over a day ago go behind "more".
export function stripRuns(runs: Iterable<Workflow2Run>, scope: { session: string } | { root: (session: string) => boolean }, now: number): { recent: Workflow2Run[]; older: Workflow2Run[] } {
  const own = [...runs].filter(run => "session" in scope ? run.session === scope.session : live(run) || scope.root(run.session));
  const at = (run: Workflow2Run) => Date.parse(run.ended ?? run.started);
  const running = own.filter(live).sort((a, b) => Date.parse(b.started) - Date.parse(a.started));
  const ended = own.filter(run => !live(run)).sort((a, b) => at(b) - at(a));
  return { recent: [...running, ...ended.filter(run => now - at(run) < DAY)], older: ended.filter(run => now - at(run) >= DAY) };
}

// A chip's progress: settled of all nodes while a one-shot run works, what waits in a persistent run's inbox, and what failed
// once a run ended badly.
export function progress(run: Workflow2Run): string {
  const total = nodeCount(run), settled = run.done + run.failed;
  if (run.inbox && live(run)) return run.waiting ? `${run.waiting} waiting` : run.running ? `${run.running} running` : "";
  if (run.state === "running") return total ? `${settled}/${total}` : "";
  if (run.failed) return `${run.failed} failed`;
  return total ? `${total} ${total === 1 ? "node" : "nodes"}` : "";
}

// "42s", "28m", "2h 5m": short enough for a chip and a card.
export function shortSpan(ms: number): string {
  const seconds = Math.max(0, Math.floor(ms / 1000));
  if (ms < 1000) return "<1s";
  if (seconds < 60) return `${seconds}s`;
  const minutes = Math.floor(seconds / 60), hours = Math.floor(minutes / 60);
  return hours ? (minutes % 60 ? `${hours}h ${minutes % 60}m` : `${hours}h`) : `${minutes}m`;
}
export const span = (from: string | undefined, to: string | undefined, now: number): string => from ? shortSpan((to ? Date.parse(to) : now) - Date.parse(from)) : "";

export const runWords: Record<Workflow2State, { word: string; tone?: "working" | "failed" }> = {
  running: { word: "Running", tone: "working" }, idle: { word: "Idle" }, done: { word: "Done" }, failed: { word: "Failed", tone: "failed" }, stopped: { word: "Stopped" },
};
export const nodeWords: Record<Workflow2NodeState, string> = { queued: "Queued", running: "Running", done: "Done", failed: "Failed", stopped: "Stopped" };

// A card's second line: where it sits in the run and who runs it. A pipeline's lane is the item's key, which can be long.
export const nodeSub = (node: Pick<Workflow2Node, "label" | "phase" | "lane" | "profile">): string =>
  [node.phase, node.lane && !node.label.includes(node.lane) ? node.lane : "", node.profile].filter(Boolean).join(" · ");

const ended = (state: Workflow2NodeState) => state === "done" || state === "failed" || state === "stopped";

const used = (usage: Usage) => usage.inputTokens + usage.outputTokens + usage.cacheReadTokens + usage.cacheWriteTokens;

// Usage can arrive while a worker runs. Until any is reported, leave the token figure empty.
export function tokens(usage: Usage): string {
  const n = used(usage);
  if (!n) return "";
  if (n < 1000) return String(n);
  return n < 1_000_000 ? `${(n / 1000).toFixed(1)}k` : `${(n / 1_000_000).toFixed(1)}M`;
}

export const tokenDetail = (usage: Usage): string => used(usage)
  ? `${usage.inputTokens.toLocaleString()} in, ${usage.outputTokens.toLocaleString()} out, ${usage.cacheReadTokens.toLocaleString()} cache read, ${usage.cacheWriteTokens.toLocaleString()} cache write` : "";

// One node row into the graph's list. A read and the stream can cross, so a late row of the same start never undoes an end; a
// node that runs again (its box restarted) has a later start and replaces it whole.
export function applyNode(nodes: Workflow2Node[], node: Workflow2Node): Workflow2Node[] {
  const at = nodes.findIndex(item => item.key === node.key);
  if (at < 0) return [...nodes, node];
  const old = nodes[at];
  if (ended(old.state) && !ended(node.state) && node.started === old.started) return nodes;
  return nodes.with(at, node.started === old.started ? { ...node, toolCalls: Math.max(old.toolCalls, node.toolCalls) } : node);
}

// One item into the newest-first list the graph holds.
export function applyItem(items: Workflow2Item[], item: Workflow2Item): Workflow2Item[] {
  const at = items.findIndex(old => old.id === item.id);
  return at < 0 ? [item, ...items] : items.with(at, item);
}

// What a JSON result reads as: a string is its text (Markdown), anything else is data for the JSON tree (as its JSON text),
// and null is nothing. Text that is not JSON is a run's reason, shown as it is.
export function resultOf(json: string | undefined): { text: string } | { json: string; value: unknown } | undefined {
  if (!json) return undefined;
  let value: unknown;
  try { value = JSON.parse(json); } catch { return { text: json }; }
  if (value === null || value === "") return undefined;
  return typeof value === "string" ? { text: value } : { json, value };
}

// An exec node's result: { code, stdout, stderr, durationMs }.
export type ExecResult = { code: number; stdout: string; stderr: string; durationMs?: number };
export function execResult(json: string | undefined): ExecResult | undefined {
  const read = resultOf(json);
  if (!read || !("value" in read) || typeof read.value !== "object" || read.value === null) return undefined;
  const value = read.value as Record<string, unknown>;
  return typeof value.code === "number" ? { code: value.code, stdout: String(value.stdout ?? ""), stderr: String(value.stderr ?? ""), durationMs: typeof value.durationMs === "number" ? value.durationMs : undefined } : undefined;
}
// The exit code a failed exec's reason names ("exit code 1: …"), for its card.
export const exitCode = (reason: string | undefined): number | undefined => {
  const match = reason?.match(/exit code (\d+)/);
  return match ? Number(match[1]) : undefined;
};

// A workflow agent's first input includes the prompt and anything queued for it. A later input can be
// a steer from either the parent or owner, or a retry instruction. Don't guess who sent it.
export function agentConversation(items: TranscriptItem[], reply?: string) {
  const first = items[0];
  const prompt = first?.kind === "steer" && !first.index ? first : undefined;
  const last = items.findLast(item => item.kind === "text");
  const messages = (prompt ? items.slice(1) : items).map(item => {
    // A final answer also arrives via workflow.node. Use it to complete a clipped preview in place.
    if (item === last && item.more && item.text && reply?.startsWith(item.text)) return { ...item, text: reply, more: false };
    // Agents post to their parent through a tool. Keep the actual call (including any paths) inspectable.
    if (item.kind !== "tool" || item.tool !== "post" || !item.ended || item.failed || item.posts?.length) return item;
    const args = parsedJson(item.arguments ?? "");
    if (!args || typeof args !== "object" || Array.isArray(args) || typeof args.text !== "string" || !args.text) return item;
    const post: TranscriptItem = { id: "post:" + item.id, turn: item.turn, kind: "post", at: item.at, text: args.text };
    return { ...item, posts: [post] };
  });
  // Pi joins the answers before and after a steer with a blank line. Match whole text
  // blocks in order, skipping tool narration. A missing block keeps the complete fallback.
  let remaining = reply?.trim();
  for (let i = messages.length - 1; remaining && i >= 0; i--) {
    const item = messages[i];
    const text = item.kind === "text" && item.text?.trim();
    if (!text) continue;
    if (remaining === text) remaining = "";
    else if (remaining.endsWith("\n" + text)) remaining = remaining.slice(0, -text.length).trimEnd();
  }
  return { prompt, messages, fallback: remaining ? reply : undefined };
}

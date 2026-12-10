import { shortPaths } from "./feed.ts";
import { parsedJson } from "./json.ts";
import { jsonFields, reading, type Field } from "./workflow.ts";
import type { Event, TranscriptItem, TranscriptPart, TranscriptStep } from "./contract.gen.ts";

export type StepKind = "read" | "edit" | "write" | "search" | "list" | "run" | "fetch" | "advisor" | "tool";

// What a step did, not which tool did it. Each harness tool name maps to one kind; any other tool keeps its own name,
// written as words, so the view never shows a tool ID (r8).
const kinds: Record<string, StepKind> = {
  read: "read", edit: "edit", write: "write", grep: "search", find: "search", web_search: "search", ls: "list", bash: "run", web_fetch: "fetch",
};
const verbs: Record<Exclude<StepKind, "tool">, string> = {
  read: "Read", edit: "Edited", write: "Wrote", search: "Searched", list: "Listed", run: "Ran", fetch: "Fetched", advisor: "Asked the advisor",
};

// The transcript's label is the tool name and then its target, as "bash go test ./...". target is short for the row;
// full is for its tooltip.
export function stepTitle({ tool, label }: Pick<TranscriptStep, "tool" | "label">): { kind: StepKind; verb: string; target: string; full: string } {
  const kind = kinds[tool] ?? (tool.split("__").at(-1) === "advisor" ? "advisor" : "tool");
  const words = tool.split("__").at(-1)!.replace(/[_-]+/g, " ").trim();
  const verb = kind === "tool" ? words.charAt(0).toUpperCase() + words.slice(1) : verbs[kind];
  const full = label.startsWith(tool) ? label.slice(tool.length).trim() : label;
  return { kind, verb, target: shortPaths(full), full };
}

// A session's activity label starts with its tool name. bash and an MCP tool's ID read as their step title instead (r8).
export function activityLabel(label: string): string {
  const tool = label.split(" ", 1)[0];
  if (tool !== "bash" && !tool.startsWith("mcp__")) return label;
  const { verb, target } = stepTitle({ tool, label });
  return target ? `${verb} ${target}` : verb;
}

export function titleOf(item: TranscriptItem) {
  let target = "";
  // Tool arguments are an untrusted JSON string from the harness.
  try {
    const value: unknown = JSON.parse(item.arguments ?? "{}");
    if (value && typeof value === "object" && !Array.isArray(value)) {
      const entries: [string, unknown][] = Object.entries(value);
      for (const key of ["command", "path", "query", "pattern", "url", "job", "prompt"]) {
        const field = entries.find(([name]) => name === key)?.[1];
        if (typeof field === "string") { target = field; break; }
      }
      // A command's description is what it is for, as its Jobs list title is; one that ran on another machine says which, as
      // the box's own activity label does. The opened row keeps the command.
      const description = entries.find(([name]) => name === "description")?.[1];
      if (item.tool === "bash" && typeof description === "string" && description.trim()) target = description.trim();
      const host = entries.find(([name]) => name === "host")?.[1];
      if (item.tool === "bash" && typeof host === "string" && host) target = `on ${host}: ${target}`;
    }
  } catch { /* An incomplete preview has no row target; its fold keeps the full arguments. */ }
  const tool = item.tool ?? "tool";
  // The advisor row stays one quiet line: its prompt is what the row opens to.
  const title = stepTitle({ tool, label: target ? `${tool} ${target}` : "" });
  return title.kind === "advisor" ? { ...title, target: "" } : title;
}

// The advisor's reply, read from its tool result once. The tool returns {answer, note, advisor}: note says what ended the call early, with the
// answer then what it had said, and advisor is the profile. An older or cut result is the text itself.
export type AdvisorReply = { answer: string; note?: string; advisor?: string };
export function advisorReply(output: string): AdvisorReply {
  const value = parsedJson(output);
  if (!value || typeof value !== "object" || Array.isArray(value) || typeof value["answer"] !== "string") return { answer: output };
  const { note, advisor } = value;
  return { answer: value["answer"], note: typeof note === "string" ? note : undefined, advisor: typeof advisor === "string" ? advisor : undefined };
}

// An opened tool reads for a person: a command or a file's body as the text it is, and any other argument as a labelled row. A
// command's own output stays whole, JSON or not. A cut preview is not JSON yet, and the row loads the rest as it opens.
const bodies = ["command", "content", "code", "script"];
export function toolPart(part: TranscriptPart, text: string, kind: StepKind, cut: boolean): { text?: string; fields: Field[] } {
  if (part === "output" && kind === "run") return { text, fields: [] };
  if (part === "output") { const read = reading(text); return { text: read.text, fields: read.fields ?? [] }; }
  const value = parsedJson(text);
  if (!value || typeof value !== "object" || Array.isArray(value)) return { text: cut ? undefined : text, fields: [] };
  const { [bodies.find(name => typeof value[name] === "string") ?? ""]: body, ...rest } = value;
  return { text: typeof body === "string" ? body : undefined, fields: jsonFields(rest) };
}
export function activeVerb(kind: StepKind, fallback: string): string {
  const active: Record<StepKind, string> = { run: "Running", read: "Reading", edit: "Editing", write: "Writing", search: "Searching", list: "Listing", fetch: "Fetching", advisor: "Asking the advisor", tool: fallback };
  return active[kind];
}

// An injected clock keeps a live turn current without depending on wall time in tests.
export function elapsed(started: string, now: number): string {
  const seconds = Math.max(0, Math.floor((now - Date.parse(started)) / 1000));
  return seconds < 60 ? `${seconds} s` : `${Math.floor(seconds / 60)} m ${seconds % 60} s`;
}

// A step's own time, as in v1: a quick step reads in milliseconds, so it does not look like a clock that failed to move.
// A step with no end has no time.
export function stepTime({ started, ended }: Pick<TranscriptStep, "started" | "ended">): string {
  const ms = ended ? Date.parse(ended) - Date.parse(started) : 0;
  if (ms <= 0) return "";
  if (ms < 1000) return `${ms} ms`;
  return ms < 60_000 ? `${(ms / 1000).toFixed(1)} s` : `${Math.floor(ms / 60_000)} min ${Math.floor(ms % 60_000 / 1000)} s`;
}

// The turns a work row covers. The count of marks changes when a turn ends, so a row read mid-turn reads again.
export function rowTurns(events: Event[]): { turns: string[]; key: string } {
  const marks = events.flatMap(event => event.type === "turn.started" || event.type === "turn.ended" ? [event.body.turn] : []);
  const turns = [...new Set(marks)];
  return { turns, key: `${turns.join()}:${marks.length}` };
}

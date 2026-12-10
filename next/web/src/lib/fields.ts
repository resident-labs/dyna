import { count, formatTime } from "./feed.ts";
import { parsedJson, type Json } from "./json.ts";
import { formatTimelineDuration } from "./timeline.ts";

// JSON reads for a person here, on any tool's shape: no raw JSON shows in a transcript. Each value is a labelled row, a short
// list is text, an object is a group, and what is too deep or too long says how much there is.
export type Field = { label: string } & ({ kind: "text"; text: string } | { kind: "commit"; commit: string } | { kind: "branch"; branch: string } | { kind: "link"; href: string }
  | { kind: "list"; items: Field[]; inline: boolean } | { kind: "group"; fields: Field[] });

const DEPTH = 3, LIST = 20, OBJECTS = 10, TEXT = 4000, INLINE = 64, TITLE = 60;

const record = (value: Json): value is { [key: string]: Json } => typeof value === "object" && value !== null && !Array.isArray(value);
const empty = (value: Json) => value === null || value === "" || (Array.isArray(value) ? !value.length : record(value) && !Object.keys(value).length);

const shortNames = /\b(id|url|pr|ci|sha|api|sql|ui|http|html|json)\b/g;
const milliseconds = /(?:_ms|Ms)$/;
// "filesChanged" and "files_changed" both read "Files changed".
function humanized(key: string): string {
  const words = key.replace(milliseconds, "").replace(/([a-z0-9])([A-Z])/g, "$1 $2").replace(/[_-]+/g, " ").trim().toLowerCase().replace(shortNames, name => name.toUpperCase());
  return words.charAt(0).toUpperCase() + words.slice(1);
}

function stringField(label: string, key: string, text: string, depth: number): Field | undefined {
  const inner = parsedJson(text);
  if (inner !== undefined) return field(label, key, inner, depth);
  if (/^https?:\/\/\S+$/.test(text)) return { label, kind: "link", href: text };
  if (/^[0-9a-f]{40}$/.test(text) || /^[0-9a-f]{7,39}$/.test(text) && /commit|sha/i.test(key)) return { label, kind: "commit", commit: text };
  if (/branch/i.test(key) && /^\S+$/.test(text)) return { label, kind: "branch", branch: text };
  if (/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}/.test(text) && !Number.isNaN(Date.parse(text))) return { label, kind: "text", text: formatTime(text) };
  return { label, kind: "text", text: text.length > TEXT ? `${text.length.toLocaleString()} characters` : text };
}

function listField(label: string, key: string, items: Json[], depth: number): Field | undefined {
  const kept = items.filter(item => !empty(item));
  if (!kept.length) return undefined;
  const plain = kept.every(item => typeof item !== "object");
  if (kept.length > (plain ? LIST : OBJECTS) || !plain && depth >= DEPTH) return { label, kind: "text", text: count(kept.length, "item") };
  if (plain) {
    const list = kept.flatMap(item => field("", key, item, depth) ?? []);
    return { label, kind: "list", items: list, inline: list.every(item => item.kind !== "link") && kept.join(", ").length <= INLINE };
  }
  // An object in a list goes by its first short text, which is what most lists of things start with.
  const groups = kept.flatMap((item, at): Field[] => {
    if (!record(item)) return [field(`${at + 1}`, key, item, depth + 1)].filter(entry => !!entry);
    const title = Object.entries(item).find(([, value]) => typeof value === "string" && value.length <= TITLE);
    const rest = title ? Object.fromEntries(Object.entries(item).filter(([name]) => name !== title[0])) : item;
    const fields = objectFields(rest, depth + 1);
    const name = title ? String(title[1]) : `${at + 1}`;
    return fields.length ? [{ label: name, kind: "group", fields }] : [{ label: "", kind: "text", text: name }];
  });
  return groups.length ? { label, kind: "group", fields: groups } : undefined;
}

function field(label: string, key: string, value: Json, depth: number): Field | undefined {
  if (value === null || empty(value)) return undefined;
  if (typeof value === "boolean") return { label, kind: "text", text: value ? "Yes" : "No" };
  if (typeof value === "number") return { label, kind: "text", text: milliseconds.test(key) ? formatTimelineDuration(value) : value.toLocaleString() };
  if (typeof value === "string") return stringField(label, key, value, depth);
  if (Array.isArray(value)) return listField(label, key, value, depth);
  if (depth >= DEPTH) return { label, kind: "text", text: count(Object.keys(value).length, "field") };
  const fields = objectFields(value, depth + 1);
  return fields.length ? { label, kind: "group", fields } : undefined;
}

function objectFields(value: { [key: string]: Json }, depth: number): Field[] {
  return Object.entries(value).flatMap(([key, item]) => field(humanized(key), key, item, depth) ?? []);
}

export function jsonFields(value: Json): Field[] {
  if (Array.isArray(value)) return [listField("Items", "items", value, 0)].filter(entry => !!entry);
  return record(value) ? objectFields(value, 0) : [];
}

// What a script returned or a command wrote: JSON reads as fields, and anything else as the text it is.
export type Reading = { text: string; fields?: undefined } | { fields: Field[]; text?: undefined };
export function reading(text: string): Reading {
  const value = parsedJson(text);
  return value === undefined ? { text } : { fields: jsonFields(value) };
}

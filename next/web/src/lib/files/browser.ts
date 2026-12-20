import { sharedMedia, sharedURL, parentPath, sharedFileSize, type MessageSource, type SharedEntry } from "../shared.ts";
import { sharedChild } from "../shared-tree.ts";
import type { MediaItem } from "../media.ts";

export type Preview = { items: MediaItem[]; initial: number };
export type FileRequest = { path: string; source: MessageSource } | Preview;
export type Listing = { folder: string; entries: SharedEntry[]; filter?: string };

export async function readDirectory(room: string, path: string, signal?: AbortSignal) {
  const response = await fetch(`/v1/rooms/${encodeURIComponent(room)}/shared/tree?${new URLSearchParams({ path })}`, { signal });
  if (!response.ok) throw new Error("Folder unavailable");
  const { entries }: { entries: SharedEntry[] } = await response.json();
  return entries;
}

// One optional, flat set of alternatives. Stars separate ordered literal fragments, never a regex.
// Cap both dimensions before expanding, so a pasted expression can't multiply work without bound.
export function filePattern(name: string) {
  if (name.length > 512) return;
  const group = /^([^{}]*)\{([^{}]*,[^{}]*)\}([^{}]*)$/.exec(name);
  if (!group && !name.includes("*")) return;
  const choices = group ? group[2].split(",") : [name];
  if (choices.length > 32) return;
  const alternatives = choices.map(choice => (group ? group[1] + choice + group[3] : choice).split(/\*+/));
  return (file: string) => alternatives.some(parts => {
    if (parts.length === 1) return file === parts[0];
    if (!file.startsWith(parts[0]) || !file.endsWith(parts.at(-1)!)) return false;
    let offset = parts[0].length;
    for (let i = 1; i < parts.length - 1; i++) {
      const index = file.indexOf(parts[i], offset);
      if (index < 0) return false;
      offset = index + parts[i].length;
    }
    return offset <= file.length - parts.at(-1)!.length;
  });
}

export async function resolveFiles(room: string, request: FileRequest, signal: AbortSignal): Promise<Listing | Preview> {
  if ("items" in request) return request;
  const { path, source } = request;
  const folder = path.replace(/\/$/, "");
  if (path && !path.endsWith("/")) {
    const name = path.split("/").at(-1)!;
    const matches = filePattern(name);
    if (matches) {
      const parent = parentPath(path);
      const entries = await readDirectory(room, parent, signal);
      const exact = entries.find(entry => entry.name === name);
      if (!exact) return { folder: parent, filter: name, entries: entries.filter(entry => !entry.dir && matches(entry.name)) };
      if (!exact.dir) return { items: [sharedMedia(room, path, source, exact.size, exact.modified)], initial: 0 };
    } else {
      // The existing one-byte size probe also distinguishes a slashless folder (wrong path kind).
      // Other failures go to the viewer's normal missing-file and Show in folder recovery.
      const response = await fetch(sharedURL(room, path), { signal, headers: { Range: "bytes=0-0" } });
      void response.body?.cancel();
      if (response.status !== 400) {
        const item = sharedMedia(room, path, source, sharedFileSize(response), response.headers.get("Last-Modified") ?? undefined);
        item.available = response.ok || response.status === 416;
        return { items: [item], initial: 0 };
      }
    }
  }
  return { folder, entries: await readDirectory(room, folder, signal) };
}

export function previewFiles(room: string, folder: string, entries: SharedEntry[], selected: string): Preview {
  const items = entries.filter(entry => !entry.dir).map(entry => {
    const path = sharedChild(folder, entry.name);
    return sharedMedia(room, path, { key: `shared:${path}`, from: { kind: "owner" }, at: entry.modified }, entry.size, entry.modified);
  });
  return { items, initial: items.findIndex(item => item.sharedPath === selected) };
}

import type { TokenizerAndRendererExtension } from "marked";

const root = "/box/shared";
const pathText = /\/box\/shared(?:\/[^\s`\])<>"']*|(?=[.,:;!]*(?:$|[\s`\])}>"'])))/g;

// Keep wildcards in prose from becoming Markdown emphasis (even across two paths).
// This only reserves plain text. Linking still happens after sanitizing, outside existing links and fences.
export const sharedPathToken: TokenizerAndRendererExtension = {
  name: "sharedPath",
  level: "inline",
  start: text => text.indexOf(root + "/"),
  tokenizer(src) {
    if (!src.startsWith(root + "/")) return;
    const raw = src.match(/^[^\s`\])<>"']+/)![0];
    if (raw.includes("*")) return { type: "text", raw, text: raw };
  },
};

// A Markdown link's address is a URL, so its escapes decode to the name and a query or fragment is no part of it. Only
// the shared folder opens: undefined for any other box path, a dot segment that could leave the folder, or a malformed
// escape. decodeURIComponent reports a malformed escape only by throwing, hence the catch.
export function sharedLinkPath(href: string): string | undefined {
  const match = /^\/box\/shared(?:\/([^?#]*))?(?:[?#]|$)/.exec(href);
  if (!match) return undefined;
  let path: string;
  try { path = decodeURIComponent(match[1] ?? ""); } catch { return undefined; }
  return path.split("/").some(part => part === "." || part === "..") ? undefined : path;
}

export function sharedPaths(text: string, inlineCode = false) {
  // A code span containing one path gives us its boundaries, even with spaces and punctuation.
  if (inlineCode && text.startsWith(root + "/") && !text.includes(root + "/", root.length)) {
    return [{ start: 0, text, path: text.slice(root.length + 1) }];
  }
  return Array.from(text.matchAll(pathText), match => {
    let value = match[0].replace(/[.,:;!]+$/, "");
    if (value.endsWith("}") && !value.includes("{")) value = value.slice(0, -1);
    return { start: match.index, text: value, path: value.slice(root.length + 1) };
  });
}

import { Marked, type Token, type TokenizerAndRendererExtension, type Tokens } from "marked";
import { mentionCandidate, mentionName, mentionStart } from "./mentions.ts";
import { sharedURL } from "./shared.ts";
import { sharedLinkPath, sharedPaths, sharedPathToken } from "./files/links.ts";

// A candidate @name passes through parsing and sanitizing as text between two Unicode noncharacters. Parse removes those
// from the source, so no author can write one. Parsing knows no room and its result is cached by text, so showMentions
// resolves candidates as each post shows. Marked's state keeps links and raw HTML out, and it never tokenizes code inline.
const mention: TokenizerAndRendererExtension = {
  name: "mention",
  level: "inline",
  start: mentionStart,
  tokenizer(src, tokens) {
    const { inLink, inRawBlock } = this.lexer.state;
    // A web address after the @ stays the link it always was.
    if (src[0] !== "@" || inLink || inRawBlock || /^@(?:https?:\/\/|ftp:\/\/|www\.)/i.test(src)) return undefined;
    const name = mentionCandidate(tokens.at(-1)?.raw.at(-1), src.slice(1));
    return name ? { type: "mention", raw: `@${name}`, name } : undefined;
  },
  renderer: ({ name }) => `﷐${name}﷑`,
};

// Post images wait for the files view, so each one becomes a link to its web address, labeled with its alt text.
// An image without a web address keeps its label as plain text. An image inside a link, at any depth, becomes its
// label, so the link does not nest another link. A link to a file:///box/ URL, which the sanitizer would strip, keeps
// its path, so showTextLinks can open it as a shared file.
const markdown = new Marked({
  extensions: [mention, sharedPathToken],
  walkTokens(token) {
    if (token.type !== "link") return;
    token.href = token.href.replace(/^file:\/\/(?=\/box\/)/, "");
    if (token.tokens) token.tokens = labelImages(token.tokens);
  },
  renderer: {
    // Raw HTML shows as the text it is. The sanitizer would drop any tag it does not know, so a placeholder such as
    // <name> vanished from a post; agents and the owner write Markdown, not HTML. A block keeps its lines, as a paragraph does.
    // A <br>, which agents write in table cells, still breaks the line, and a comment still shows nothing.
    html({ text, block }: Tokens.HTML | Tokens.Tag): string {
      if (/^<br\s*\/?>$/i.test(text.trim())) return "<br>";
      if (text.startsWith("<!--")) return "";
      return block ? `<p>${escapeHtml(text.trimEnd()).replace(/\n/g, "<br>")}</p>\n` : escapeHtml(text);
    },
    image({ href, text }: Tokens.Image): string {
      const label = escapeHtml(text || "Image");
      if (!/^https?:\/\//i.test(href)) return label;
      return `<a href="${escapeHtml(href)}">${label}</a>`;
    },
  },
});

// Replaces each image in a token list, and in the lists nested under it, with its label as text.
function labelImages(tokens: Token[]): Token[] {
  return tokens.map((child): Token => {
    if (child.type === "image") return { type: "text", raw: child.raw, text: child.text || "Image" };
    if ("tokens" in child && child.tokens) child.tokens = labelImages(child.tokens);
    return child;
  });
}

// Escapes HTML but keeps entities the Markdown source already wrote, such as &amp;, so each one shows once.
function escapeHtml(text: string): string {
  return text
    .replace(/&(?!(#\d{1,7}|#[Xx][a-fA-F0-9]{1,6}|\w+);)/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;");
}

// Parses post Markdown into HTML. The shared Markdown component sanitizes the result before it reaches the page.
export function parse(text: string): string {
  return markdown.parse(text.replace(/[﷐﷑]/g, ""), { async: false, gfm: true, breaks: true });
}

// Each text renders once: a row that scrolls back in, or gets a new row object when a page loads, reuses its HTML. Parsing
// and sanitizing cost about a millisecond a post, which was most of a scroll frame. The feed keeps at most 1,000 events,
// so a full cache starts over. A value is the HTML split around its candidates, with the names at the odd places.
export function renderOnce(render: (text: string) => string): (text: string) => string[] {
  const rendered = new Map<string, string[]>();
  return text => {
    let parts = rendered.get(text);
    if (parts === undefined) {
      if (rendered.size >= 2000) rendered.clear();
      parts = render(text).split(/﷐(.*?)﷑/);
      rendered.set(text, parts);
    }
    return parts;
  };
}

// Marked already links normal URLs. Also skip URL text inside inline code, where Marked leaves it alone.
const references = /(?:[a-z][a-z0-9+.-]*:\/\/|www\.)[^\s<>"'`]+|(?<![\p{L}\p{M}\p{N}_./@&#-])([a-z0-9][a-z0-9-]{0,38}\/[a-z0-9_.-]+)#(\d+)(?![\p{L}\p{M}\p{N}_])/giu;

type TextLink = { start: number; text: string; href: string; path?: string };

export function githubReferences(text: string): TextLink[] {
  return [...text.matchAll(references)].flatMap(match => {
    const [label, repo, number] = match;
    if (!repo || !number || repo.endsWith("/.") || repo.endsWith("/..")) return [];
    return [{ start: match.index, text: label, href: `https://github.com/${repo}/issues/${number}` }];
  });
}

// Link only text nodes after sanitizing, including inline code but never code blocks or existing links. A Markdown link
// to a box path opens as a shared file of this room, as its path written as text would; without a room, or outside
// the shared folder, it loses its address and reads as text, as does any link the sanitizer stripped.
export function showTextLinks(html: string, { room, references }: { room?: string; references?: boolean }): string {
  const linkReferences = Boolean(references && /#\d/.test(html));
  if (!room && !linkReferences && !html.includes('href="/box/')) return html;
  const template = document.createElement("template");
  template.innerHTML = html;
  for (const link of template.content.querySelectorAll<HTMLAnchorElement>('a[href^="/box/"]')) {
    const path = sharedLinkPath(link.getAttribute("href")!);
    if (room === undefined || path === undefined) { link.removeAttribute("href"); continue; }
    link.href = sharedURL(room, path);
    link.dataset.sharedPath = path;
    link.removeAttribute("target");
    link.removeAttribute("rel");
  }
  const walker = document.createTreeWalker(template.content, NodeFilter.SHOW_TEXT);
  const nodes: Text[] = [];
  while (walker.nextNode()) nodes.push(walker.currentNode as Text);
  for (const node of nodes) {
    if (node.parentElement?.closest("pre, a, script, style")) continue;
    const text = node.data;
    const matches: TextLink[] = [
      ...(room ? sharedPaths(text, node.parentElement?.tagName === "CODE").map(match => ({ ...match, href: sharedURL(room, match.path) })) : []),
      ...(linkReferences ? githubReferences(text) : []),
    ].sort((a, b) => a.start - b.start);
    if (!matches.length) continue;
    const replacement = document.createDocumentFragment();
    let end = 0;
    for (const match of matches) {
      if (match.start < end) continue; // A reference inside a shared path belongs to the path.
      replacement.append(text.slice(end, match.start));
      const link = document.createElement("a");
      link.textContent = match.text;
      link.href = match.href;
      if (match.path !== undefined) link.dataset.sharedPath = match.path;
      else { link.target = "_blank"; link.rel = "noopener noreferrer"; }
      replacement.append(link);
      end = match.start + match.text.length;
    }
    replacement.append(text.slice(end));
    node.replaceWith(replacement);
  }
  return template.innerHTML;
}

// Joins a rendered text for one room: the name of a session or of another room links to it, and a group such as @everyone or @council has no link. This runs
// after sanitizing, which removes data-mention, so only this code writes it. A name holds only a mention's characters.
export function showMentions(parts: string[], room: string, sessions?: ReadonlyMap<string, string>, rooms: ReadonlyMap<string, string> = new Map(), toOwner = false): string {
  let quotes = 0;
  return parts.map((part, place) => {
    if (place % 2 === 0) {
      if (toOwner) quotes += part.split("<blockquote>").length - part.split("</blockquote>").length;
      return part;
    }
    if (!sessions) return `@${part}`;
    const name = mentionName(part, sessions), punctuation = part.slice(name.length);
    const id = sessions.get(name), group = name.toLowerCase();
    // An agent that writes to the owner calls her @user. A quote keeps its words.
    if (name === "user" && toOwner && !quotes) return `<span data-mention="user">@you</span>${punctuation}`;
    // @root is an older word for @council.
    if (!id && ["everyone", "council", "council-all", "root"].includes(group)) return `<span data-mention="${group === "root" ? "council" : group}">@${name}</span>${punctuation}`;
    const other = mentionName(part, rooms), otherID = rooms.get(other);
    if (!id && otherID) return `<a href="/r/${encodeURIComponent(otherID)}" data-mention="${other}">@${other}</a>${part.slice(other.length)}`;
    return id ? `<a href="/r/${encodeURIComponent(room)}/s/${encodeURIComponent(id)}" data-mention="${name}">@${name}</a>${punctuation}` : `@${part}`;
  }).join("");
}

export type MessageBlock = { markdown: string } | { title?: string; html?: string };

// Ask Marked where fences end, so an example inside a larger code block stays code.
// Marked also returns a code token at EOF while a reply is still streaming.
export function messageBlocks(text: string): MessageBlock[] {
  if (!/^[ ]{0,3}`{3,}\s*visual\b/m.test(text)) return [{ markdown: text }];
  const blocks: MessageBlock[] = [];
  let prose = "";
  for (const token of markdown.lexer(text)) {
    if (token.type !== "code" || !/^visual(?:\s|$)/.test(token.lang ?? "")) {
      prose += token.raw;
      continue;
    }
    if (prose.trim()) blocks.push({ markdown: prose });
    prose = "";
    const fence = /^ *(`+)/.exec(token.raw)?.[1];
    const closed = fence && token.raw.trimEnd().split("\n").at(-1)?.trimStart();
    const title = /\btitle="([^"]*)"/.exec(token.lang ?? "")?.[1];
    blocks.push({ title, html: closed && closed.startsWith(fence) && /^`+$/.test(closed) ? token.text : undefined });
  }
  if (prose.trim()) blocks.push({ markdown: prose });
  return blocks;
}

// The sessions an owner's draft mentions, by v1's composer rule (internal/roomsvc/compose.go). The text
// is sent as typed; recipients are the mentions field. An @name is a mention when it starts the text or
// follows a space or "(". A mention may end in punctuation ("@lead," is lead). Names inside `code`,
// after a letter (an email), or of no open session stay plain text. Outside code, "\@" sends a plain "@".
// Each name counts once. The engine resolves a bare name in the post's room. It reads @parent, @children,
// @siblings and @everyone as groups and @root as @council, so a session with one of these names gets no mention.
import { mentionOf } from "./name-problem.ts";
const groups = new Set(["root", "council", "council-all", "parent", "children", "siblings", "everyone"]);
export const mentionable = ({ name }: { name: string }) => !groups.has(name);
const opensName = (before: string | undefined) => !before || /[\s(]/.test(before);
// The name an @ opens, given the character before it and the text after it. Empty when it opens none.
export function mentionCandidate(before: string | undefined, after: string): string {
  // A name that goes on as a path, an address or a longer word is none, as in the engine.
  return opensName(before) ? /^[A-Za-z0-9._:-]+(?![A-Za-z0-9._:/\\@+~=#%$-])/.exec(after)?.[0] ?? "" : "";
}
// A final dot can belong to the session itself. Never turn an exact name like
// "everyone." into a broadcast by treating its dot as sentence punctuation.
export function mentionName(candidate: string, names: { has(name: string): boolean; keys(): Iterable<string> }): string {
  if (names.has(candidate)) return candidate;
  const bare = candidate.replace(/(?<=.)[.,;:!?]+$/, "");
  if (names.has(bare)) return bare;
  // A person types @maeve for Maeve, as the engine reads it.
  const lower = bare.toLowerCase();
  for (const name of names.keys()) if (name.toLowerCase() === lower) return name;
  return bare;
}
// Where the first @ that can open a name stands in the text, or -1.
export function mentionStart(text: string): number {
  for (let at = text.indexOf("@"); at >= 0; at = text.indexOf("@", at + 1)) if (opensName(text[at - 1])) return at;
  return -1;
}
// The session each @name shown in a post opens, as id by name. Names outlive closed sessions, so a closed session still
// opens, unless an open session has its name now.
export function mentionTargets(names: Iterable<[string, string]>, sessions: ReadonlyMap<string, { name: string; parent?: string }>, oldNames: Iterable<[string, string]> = []): Map<string, string> {
  const targets = new Map<string, string>();
  for (const [id, name] of oldNames) if (mentionable({ name })) targets.set(mentionOf(name), id);
  for (const [id, name] of names) if (!sessions.has(id) && mentionable({ name })) targets.set(mentionOf(name), id);
  for (const [id, session] of sessions) if (mentionable(session)) targets.set(mentionOf(session.name), id);
  return targets;
}
// The other rooms an @name can reach, as id by name. A name that an agent here has or had stays with the agent, as in the
// engine, which would refuse the whole post for one that closed today.
export function roomMentions(rooms: Iterable<{ id: string; name: string }>, own: string, here: Iterable<string>): Map<string, string> {
  const held = new Set([...groups, ...[...here].map(name => name.toLowerCase())]);
  return new Map([...rooms].filter(({ id, name }) => id !== own && !held.has(name.toLowerCase())).map(({ id, name }) => [name, id]));
}
// Both the composer and the send path consume the same ranges. Keep escaped @s
// intact in the editor and strip their backslash only when posting.
export function draftMentions(text: string, names: ReadonlySet<string>) {
  const hits: { start: number; name: string }[] = [];
  let out = "";
  let code = 0;
  for (let i = 0; i < text.length; i++) {
    if (text[i] === "`") {
      // A code span closes only with the backtick run that opened it.
      let end = i;
      while (text[end] === "`") end++;
      code = code === 0 ? end - i : code === end - i ? 0 : code;
      out += text.slice(i, end);
      i = end - 1;
      continue;
    }
    if (!code && text[i] === "\\" && text[i + 1] === "@") continue;
    if (!code && text[i] === "@") {
      const name = mentionName(mentionCandidate(text[i - 1], text.slice(i + 1)), names);
      if (names.has(name)) hits.push({ start: i, name });
    }
    out += text[i];
  }
  return { text: out, hits };
}

// Whether an agent's text names the owner, by the engine's rule (room.MentionNames), where a quoted line names nobody. The
// post itself only lists the sessions it went to.
export const namesUser = (text: string): boolean => text.includes("@user") && draftMentions(text, new Set(["user"])).hits.some(({ start }) =>
  text.startsWith("@user", start) && /(?:^|\n)(?![ \t]*>)[^\n]*$/.test(text.slice(0, start)) && /^[ \t\r\n(]?$/.test(text.slice(Math.max(0, start - 1), start)));

export function parseMentions(draft: string, sessions: Iterable<{ name: string; parent?: string }>, oldNames: Iterable<string> = [], rooms: Iterable<string> = []): { text: string; mentions: string[] } {
  const open = [...sessions];
  const names = new Set([...oldNames, ...open.filter(mentionable).map(({ name }) => name)].map(mentionOf));
  for (const name of rooms) names.add(name);
  if (open.length) names.add("everyone").add("council").add("council-all").add("root");
  const { text, hits } = draftMentions(draft, names);
  return { text: text.trim(), mentions: [...new Set(hits.map(hit => hit.name))] };
}

// The @word the caret ends, by the same rule: it starts the text or follows a space, a line break or "(".
export function mentionToken(text: string, caret: number): { start: number; query: string } | undefined {
  const match = /(?:^|[\s(])@([A-Za-z0-9._:-]*)$/.exec(text.slice(0, caret));
  return match ? { start: caret - match[1].length - 1, query: match[1] } : undefined;
}

const boundary = (name: string, i: number) => i === 0 || "-_.:".includes(name[i - 1]);

// Keep the best path ending at each character. An initial at a segment start
// beats an interior letter, even when the interior letter came first (council-neon).
function subsequence(name: string, query: string) {
  type Path = { score: number; hits: number[] };
  let paths: (Path | undefined)[] = [];
  for (let q = 0; q < query.length; q++) {
    const next: (Path | undefined)[] = [];
    let best: Path | undefined;
    for (let i = q; i < name.length; i++) {
      const adjacent = paths[i - 1];
      if (adjacent && (!best || adjacent.score > best.score)) best = adjacent;
      if (name[i] !== query[q] || (q && !best)) continue;
      const join = adjacent && adjacent.score + 1 > (best?.score ?? 0);
      const prior = join ? adjacent : best;
      next[i] = { score: (prior?.score ?? 0) + (join ? 1 : 0) + (boundary(name, i) ? 2 : 0), hits: [...prior?.hits ?? [], i] };
    }
    if (!next.length) return;
    paths = next;
  }
  return paths.reduce((best, path) => path && (!best || path.score > best.score) ? path : best);
}

// The best matches first. A room comes after every agent, unless its whole name is typed.
export function matchMentions<T extends { name: string; room?: boolean }>(items: T[], query: string, limit = 8) {
  if (!query) return items.filter((item, i) => i || item.name !== "everyone").slice(0, limit).map(item => ({ ...item, hits: [] as number[] }));
  const q = query.toLowerCase();
  return items.flatMap(item => {
    const name = item.name.toLowerCase();
    const first = name.indexOf(q);
    if (first < 0) {
      const path = subsequence(name, q);
      return path ? [{ item, tier: 4, order: -path.score, hits: path.hits }] : [];
    }
    let at = first;
    while (at >= 0 && !boundary(name, at)) at = name.indexOf(q, at + 1);
    const tier = item.name === query ? -1 : name === q ? 0 : at === 0 ? 1 : at > 0 ? 2 : 3;
    const order = at < 0 ? first : at;
    return [{ item, tier, order, hits: Array.from(q, (_, i) => order + i) }];
  }).sort((a, b) => Number(!!a.item.room && a.tier > 0) - Number(!!b.item.room && b.tier > 0) || a.tier - b.tier || a.order - b.order || a.item.name.length - b.item.name.length || a.item.name.localeCompare(b.item.name))
    .slice(0, limit).map(({ item, hits }) => ({ ...item, hits }));
}

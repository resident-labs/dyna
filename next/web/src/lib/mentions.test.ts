import { test } from "node:test";
import { hue } from "./identity.ts";
import assert from "node:assert/strict";
import { draftMentions, matchMentions, mentionTargets, mentionToken, namesUser, parseMentions, roomMentions } from "./mentions.ts";

test("a text names the owner by the engine's rule", () => {
  for (const text of ["@user hi", "done.\n@user, look", "cc (@user), @lead", "> @user said so\n@user yes", "2 > 1, @user", "a `@user` @user."]) assert.ok(namesUser(text), text);
  for (const text of ["plain text", "me@user.dev", "\\@user", "`@user`", "```\n@user\n```", "> @user said so", "a\n \t> so @user", "**@user**", "a\u00a0@user", "@user/pkg", "@users", "@User", "> @user\n@User"]) assert.ok(!namesUser(text), text);
});

test("a draft mentions open sessions by v1's rule, once each, and leaves other @text alone", () => {
  const names = [{ name: "root" }, { name: "lead-web", parent: "s1" }, { name: "parent", parent: "s1" }];
  assert.deepEqual(parseMentions("@root, @lead-web please check (@root) and @lead-web.", names),
    { text: "@root, @lead-web please check (@root) and @lead-web.", mentions: ["root", "lead-web"] });
  // The engine reads @parent as a group, which the owner has none of. @root is another word for @council.
  assert.deepEqual(parseMentions("ask @parent", names), { text: "ask @parent", mentions: [] });
  assert.deepEqual(parseMentions("ask @root or @council", [{ name: "Ada" }]).mentions, ["root", "council"]);
  assert.deepEqual(parseMentions("@ghost mail me@root.dev, see `@root` or \\@root", names),
    { text: "@ghost mail me@root.dev, see `@root` or @root", mentions: [] });
  assert.deepEqual(parseMentions("@root", names), { text: "@root", mentions: ["root"] });
});

test("a name counts in any letter case, and a renamed session's old name still reaches it", () => {
  const names = [{ name: "root" }, { name: "Maeve", parent: "s1" }];
  assert.deepEqual(parseMentions("@maeve, and @Maeve. Also @fix-ci-2", names, ["fix-ci-2"]).mentions, ["Maeve", "fix-ci-2"]);
  const open = new Map([["s2", { name: "Maeve", parent: "s1" }]]);
  assert.deepEqual(Object.fromEntries(mentionTargets([], open, [["s2", "fix-ci-2"]])), { "fix-ci-2": "s2", Maeve: "s2" });
});

test("a shown name opens its open session, or a closed one the room still knows, and groups open nothing", () => {
  const names: [string, string][] = [["s1", "lead"], ["s2", "lead"], ["s3", "gone"], ["s4", "root"], ["s5", "parent"], ["s6", "root"]];
  const open = new Map([["s2", { name: "lead", parent: "s4" }], ["s4", { name: "root" }], ["s5", { name: "parent", parent: "s4" }], ["s6", { name: "root", parent: "s4" }]]);
  assert.deepEqual(Object.fromEntries(mentionTargets(names, open)), { lead: "s2", gone: "s3" });
});

test("the mention list opens on an @word that ends at the caret, by the mention rule", () => {
  assert.deepEqual(mentionToken("ask (@le", 8), { start: 5, query: "le" });
  assert.deepEqual(mentionToken("@", 1), { start: 0, query: "" });
  assert.equal(mentionToken("mail me@ro", 10), undefined);
  assert.equal(mentionToken("@lead now", 9), undefined);
});

const options = (names: string[]) => names.map(name => ({ name }));
const ranked = (names: string[], query: string, limit?: number) => matchMentions(options(names), query, limit).map(item => item.name);

test("bare @ preserves root first, while typed queries rank everyone like a session", () => {
  const names = ["root", "everyone", "big-neon", "echo"];
  assert.deepEqual(ranked(names, ""), names);
  assert.deepEqual(ranked(["everyone"], ""), []);
  assert.deepEqual(ranked(names, "e"), ["echo", "everyone", "big-neon"]);
  for (const query of ["ev", "everyone"]) assert.deepEqual(ranked(names, query), ["everyone"]);
});

test("exact, prefix, segment, substring, then subsequence, limiting only after ranking", () => {
  const names = ["council-neon", "no-match", "n-e-o-n", "xneon", "big-neon", "Neonator", "NEON"];
  assert.deepEqual(ranked(names, "neon"), ["NEON", "Neonator", "big-neon", "council-neon", "xneon", "n-e-o-n"]);
  assert.deepEqual(ranked(names, "NeOn", 2), ["NEON", "Neonator"]);
  assert.deepEqual(ranked(["abc:go", "b.go", "a_go", "b-go-fast", "ago"], "GO"), ["a_go", "b.go", "b-go-fast", "abc:go", "ago"]);
});

test("fuzzy initials highlight segment starts and prefer consecutive hits", () => {
  const names = options(["council-neon", "big-neon", "coin"]);
  assert.deepEqual(matchMentions(names, "cn"), [{ name: "council-neon", hits: [0, 8] }, { name: "coin", hits: [0, 3] }]);
  assert.deepEqual(matchMentions(names, "BN"), [{ name: "big-neon", hits: [0, 4] }]);
  assert.deepEqual(ranked(["a1b2c", "ab123c"], "abc"), ["ab123c", "a1b2c"]);
  assert.deepEqual(matchMentions(names, "nnnn"), []);
});

test("everyone is a single room address, not a session, and only offered in an open room", () => {
  const names = options(["root", "big-neon"]);
  assert.deepEqual(parseMentions("@everyone, @root (@everyone)", names).mentions, ["everyone", "root"]);
  assert.deepEqual(parseMentions("@everyone", []).mentions, []);
  assert.deepEqual(parseMentions("`@everyone` `` @everyone `` \\@everyone", names), { text: "`@everyone` `` @everyone `` @everyone", mentions: [] });
  assert.equal(mentionTargets([["s", "everyone"]], new Map()).size, 0);
});

test("draft ranges keep repeated mentions and original offsets around code and escapes", () => {
  const text = "  @root, \\@everyone ` @root `\n@everyone (@root). ";
  const { hits } = draftMentions(text, new Set(["root", "everyone"]));
  assert.deepEqual(hits, [{ name: "root", start: 2 }, { name: "everyone", start: text.lastIndexOf("@everyone") }, { name: "root", start: text.lastIndexOf("@root") }]);
});

test("exact case and trailing dots identify individual sessions before everyone", () => {
  const names = ["root", "everyone", "Everyone", "everyone."];
  for (const query of ["everyone", "Everyone", "everyone."]) {
    const [picked] = ranked(names, query);
    assert.equal(picked, query);
    assert.deepEqual(parseMentions(`@${picked} `, options(names.slice(2))).mentions, [query]);
  }
  assert.deepEqual(parseMentions("Hello @everyone.", options(["root"])).mentions, ["everyone"]);
});

test("nonbreaking spaces open the same mentions for completion, highlighting and sending", () => {
  for (const before of ["\u00a0", "hello\u00a0"]) {
    const text = `${before}@everyone`;
    assert.deepEqual(mentionToken(text, text.length), { start: before.length, query: "everyone" });
    assert.deepEqual(draftMentions(text, new Set(["everyone"])).hits, [{ start: before.length, name: "everyone" }]);
    assert.deepEqual(parseMentions(text, options(["root"])), { text: text.trim(), mentions: ["everyone"] });
  }
});

test("a name with a space is written with a hyphen, and keeps its color", () => {
  const open = [{ name: "Brother Opus" }, { name: "echo", parent: "x" }];
  assert.deepEqual(parseMentions("Hi @brother-opus, and @Brother-Opus", open).mentions, ["Brother-Opus"]);
  assert.equal(mentionTargets([], new Map([["s", open[0]]])).get("Brother-Opus"), "s");
  assert.equal(hue("Brother Opus"), hue("Brother-Opus"));
});

test("another room's name is a mention unless an agent here has or had it", () => {
  const all = [{ id: "r1", name: "dyna" }, { id: "r2", name: "ai" }, { id: "r3", name: "Maeve" }, { id: "r4", name: "council" }];
  const rooms = roomMentions(all, "r1", ["maeve"]);
  assert.deepEqual([...rooms], [["ai", "r2"]]);
  assert.deepEqual(parseMentions("@AI, can you and @Maeve look? Not @dyna", [{ name: "Maeve" }], [], rooms.keys()).mentions, ["ai", "Maeve"]);
});

test("an agent here is offered before a room, unless the room's whole name is typed", () => {
  const items = [{ name: "ai", room: true }, { name: "Maine" }, { name: "Aiden" }];
  assert.deepEqual(matchMentions(items, "a").map(item => item.name), ["Aiden", "Maine", "ai"]);
  assert.equal(matchMentions(items, "ai")[0].name, "ai");
});

test("a name that goes on as a path, an address or a longer word is no mention", () => {
  for (const text of ["@ai/src", "@ai\\\\src", "@ai+x", "@ai@host", "@ai=1", "@ai-tools"]) assert.deepEqual(parseMentions(text, [{ name: "Ada" }], [], ["ai"]).mentions, [], text);
  for (const text of ["@ai", "@ai.", "(@ai)", "@ai's", "@ai, look"]) assert.deepEqual(parseMentions(text, [{ name: "Ada" }], [], ["ai"]).mentions, ["ai"], text);
});

import assert from "node:assert/strict";
import test from "node:test";
import { githubReferences, messageBlocks, parse, renderOnce, showMentions } from "./markdown.ts";

test("thread text renders bold and list markdown", () => {
  const html = parse("**Done.** Two steps:\n\n- first\n- second");
  assert.match(html, /<strong>Done\.<\/strong>/);
  assert.match(html, /<li>first<\/li>/);
});

test("a post image becomes a link labeled with its alt text", () => {
  const html = parse("See ![Quarterly chart](https://example.com/q3.png)");
  assert.doesNotMatch(html, /<img/);
  assert.match(html, /<a href="https:\/\/example\.com\/q3\.png">Quarterly chart<\/a>/);
});

test("a post image without alt text is labeled Image, and an unsafe image gets no link", () => {
  assert.match(parse("![](https://example.com/a.png)"), /<a href="https:\/\/example\.com\/a\.png">Image<\/a>/);
  const unsafe = parse("![Logo](javascript:alert(1))");
  assert.doesNotMatch(unsafe, /<a /);
  assert.doesNotMatch(unsafe, /javascript/);
  assert.match(unsafe, /Logo/);
});

test("a linked post image shows its label as one link", () => {
  assert.equal(parse("[![Logo](https://a.com/x.png)](https://b.com/)"), '<p><a href="https://b.com/">Logo</a></p>\n');
});

test("an image address and label keep each entity once", () => {
  assert.equal(
    parse("![A &amp; B](https://example.com/?a=1&amp;b=2)"),
    '<p><a href="https://example.com/?a=1&amp;b=2">A &amp; B</a></p>\n',
  );
});

test("an image nested in formatting inside a link shows its label without a nested link", () => {
  assert.equal(
    parse("[**![Logo](https://a.com/x.png)**](https://b.com/)"),
    '<p><a href="https://b.com/"><strong>Logo</strong></a></p>\n',
  );
});

// The app's path without the sanitizer, which needs a browser: the render, its cache, then the room's names.
const sessions = new Map([["review-lead", "s1"], ["root", "s0"]]);
const shown = (text: string) => showMentions(renderOnce(parse)(text), "my room", sessions);
const pill = (name: string, id: string) => `<a href="/r/my%20room/s/${id}" data-mention="${name}">@${name}</a>`;

test("a known name links to its session wherever the mention rule finds it, without its punctuation", () => {
  assert.equal(shown("ask @review-lead, then (@root)."), `<p>ask ${pill("review-lead", "s1")}, then (${pill("root", "s0")}).</p>\n`);
  assert.equal(shown("@root"), `<p>${pill("root", "s0")}</p>\n`);
  assert.equal(shown("line\n@root"), `<p>line<br>${pill("root", "s0")}</p>\n`);
  for (const text of ["# @root", "- @root", "> @root", "**@root**", "| a |\n|---|\n| @root |"]) assert.ok(shown(text).includes(pill("root", "s0")), text);
});

test("an unknown handle and an email stay as they were", () => {
  assert.equal(shown("thanks @levzzz5154!"), "<p>thanks @levzzz5154!</p>\n");
  assert.equal(shown("@root.dev and @rootless"), "<p>@root.dev and @rootless</p>\n");
  assert.equal(shown("mail me@root.dev or a.b@root.dev"), '<p>mail <a href="mailto:me@root.dev">me@root.dev</a> or <a href="mailto:a.b@root.dev">a.b@root.dev</a></p>\n');
  assert.equal(shown("me@root, [@root and \\@root"), "<p>me@root, [@root and @root</p>\n");
});

test("no name links inside code, links or raw HTML, and a web address after an @ stays a link", () => {
  for (const text of ["`@root`", "``a @root``", "```\n@root\n```", "    @root", "[@root](https://a.com/)", "[see @root](https://a.com/)", "<https://a.com/@root>", "https://a.com/@root",
    '<a href="https://a.com/">@root</a>', "x <a href='https://a.com/'> @root</a>", "<code> @root</code>", "<div>@root</div>", "![@root](https://a.com/x.png)"]) {
    assert.doesNotMatch(shown(text), /data-mention/, text);
  }
  assert.match(shown("@https://a.com/"), /<a href="https:\/\/a\.com\/">https:\/\/a\.com\/<\/a>/);
  assert.match(shown("@www.a.com"), /<a href="http:\/\/www\.a\.com">www\.a\.com<\/a>/);
});

test("an author cannot write a candidate", () => {
  assert.equal(shown("﷐root﷑ and `﷐root﷑`"), "<p>root and <code>root</code></p>\n");
});

test("GitHub references link only qualified owner/repo#N references", () => {
  const text = "(#123), and Owner/repo.name#45.";
  const explicit = { start: text.indexOf("Owner/"), text: "Owner/repo.name#45", href: "https://github.com/Owner/repo.name/issues/45" };
  assert.deepEqual(githubReferences(text), [explicit]);
  assert.deepEqual(githubReferences("#123"), []);
  assert.deepEqual(githubReferences("‘Owner/repo#123’ and owner/repo#456!").map(match => match.text), ["Owner/repo#123", "owner/repo#456"]);
});

test("GitHub references need word boundaries and are not found in URLs or entities", () => {
  for (const text of ["foo#123", "í#123", "#123abc", "#123_", "##123", "&#123;", "&#x123;", "/a/#123", "https://example.org/(#123)",
    "https://github.com/owner/repo#123", "ftp://owner/repo#123", "www.example.org/repo#123", "site.example/repo#123",
    "owner/..#123", "owner/.#123", "foo/owner/repo#123", "íowner/repo#123", "owner/repo#123abc", "owner/repo#123_"]) {
    assert.deepEqual(githubReferences(text), [], text);
  }
});

test("a text renders once however often and wherever it shows", () => {
  let renders = 0;
  const render = renderOnce(text => { renders++; return parse(text); });
  for (let i = 0; i < 1000; i++) {
    showMentions(render("ask @review-lead"), "a", sessions);
    showMentions(render("ask @review-lead"), "b", new Map());
    render("no name here");
  }
  assert.equal(renders, 2);
  // A session that appears later needs no new render, and a text with no name is one piece, the page's HTML unsplit.
  assert.equal(showMentions(render("ask @review-lead"), "b", new Map()), "<p>ask @review-lead</p>\n");
  assert.equal(showMentions(render("ask @review-lead"), "b", new Map([["review-lead", "s9"]])), `<p>ask <a href="/r/b/s/s9" data-mention="review-lead">@review-lead</a></p>\n`);
  assert.deepEqual(render("no name here"), ["<p>no name here</p>\n"]);
  assert.equal(renders, 2);
});

test("raw HTML in a post shows as the text it is, so a placeholder such as <name> stays", () => {
  assert.equal(parse('"<name> woke." when claimed'), "<p>&quot;&lt;name&gt; woke.&quot; when claimed</p>\n");
  assert.equal(parse("a <b>bold</b> b"), "<p>a &lt;b&gt;bold&lt;/b&gt; b</p>\n");
  assert.equal(parse("<div>\none\n</div>"), "<p>&lt;div&gt;<br>one<br>&lt;/div&gt;</p>\n");
  assert.equal(parse("<https://a.com/x>"), '<p><a href="https://a.com/x">https://a.com/x</a></p>\n');
  assert.match(parse("| a |\n| - |\n| one<br>two |"), /<td>one<br>two<\/td>/);
  assert.equal(parse("before <!-- note --> after"), "<p>before  after</p>\n");
  assert.equal(parse("<!-- note -->\n\ntext"), "<p>text</p>\n");
  assert.doesNotMatch(parse("one\n<br>\ntwo"), /&lt;br/);
});

test("visual fences interleave with prose and stay inert until closed", () => {
  const source = 'Intro\n```visual title="Turn share"\n<script>draw()</script>\n';
  assert.deepEqual(messageBlocks(source), [{ markdown: "Intro\n" }, { title: "Turn share", html: undefined }]);
  assert.deepEqual(messageBlocks(source + '```\nMore\n```visual\n<b>2</b>\n```'), [
    { markdown: "Intro\n" }, { title: "Turn share", html: "<script>draw()</script>" },
    { markdown: "More\n" }, { title: undefined, html: "<b>2</b>" },
  ]);
  const example = '````md\n' + source + '```\n````';
  assert.deepEqual(messageBlocks(example), [{ markdown: example }]);
});

test("everyone is a mention without a session link, except in code or when mentions are disabled", () => {
  assert.equal(shown("@everyone, hi!"), '<p><span data-mention="everyone">@everyone</span>, hi!</p>\n');
  assert.equal(shown("Hey @council, hi! @council-all"), '<p>Hey <span data-mention="council">@council</span>, hi! <span data-mention="council-all">@council-all</span></p>\n');
  assert.equal(shown("@Council"), '<p><span data-mention="council">@Council</span></p>\n');
  assert.equal(shown("`@everyone`"), "<p><code>@everyone</code></p>\n");
  assert.equal(showMentions(renderOnce(parse)("@everyone"), "room"), "<p>@everyone</p>\n");
});

test("in a text to the owner @user reads as @you, except in code and quotes", () => {
  const shown = (text: string) => showMentions(renderOnce(parse)(text), "my room", sessions, undefined, true);
  const you = '<span data-mention="user">@you</span>';
  assert.equal(shown("@user, this is done. Ask @review-lead"), `<p>${you}, this is done. Ask ${pill("review-lead", "s1")}</p>\n`);
  assert.equal(shown("`@user`, @User and @users"), "<p><code>@user</code>, @User and @users</p>\n");
  assert.equal(shown("> does @user work?\n\n@user yes"), `<blockquote>\n<p>does @user work?</p>\n</blockquote>\n<p>${you} yes</p>\n`);
  assert.equal(showMentions(renderOnce(parse)("does @user work?"), "my room", sessions), "<p>does @user work?</p>\n");
});

test("a trailing dot stays in a session link when it belongs to the name", () => {
  const parts = renderOnce(parse)("@everyone.");
  assert.equal(showMentions(parts, "my room", new Map([["everyone.", "s2"]])), `<p>${pill("everyone.", "s2")}</p>\n`);
  assert.equal(showMentions(parts, "my room", sessions), '<p><span data-mention="everyone">@everyone</span>.</p>\n');
});

test("another room's name links to that room, and an agent here comes first", () => {
  const rooms = new Map([["ai", "r2"], ["root", "r3"]]);
  assert.equal(showMentions(renderOnce(parse)("ask @ai, or @root"), "my room", sessions, rooms),
    `<p>ask <a href="/r/r2" data-mention="ai">@ai</a>, or ${pill("root", "s0")}</p>\n`);
});

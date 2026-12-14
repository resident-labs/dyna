import test from "node:test";
import assert from "node:assert/strict";
import { parse } from "../markdown.ts";
import { sharedLinkPath, sharedPaths } from "./links.ts";

test("shared paths trim punctuation and closing quotes and brackets, ignoring private paths", () => {
  assert.deepEqual(sharedPaths('Read /box/shared/design/note.md.,:; and `/box/shared/a.go` or "/box/shared/b.png") /box/work/private /box/home/private').map(match => match.path), ["design/note.md", "a.go", "b.png"]);
  assert.equal(sharedPaths("/box/shared/")[0].path, "");
  assert.equal(sharedPaths("`/box/shared/design/draft[old.md`")[0].path, "design/draft[old.md");
});

test("shared folder, brace and star mentions keep the complete path", () => {
  const pattern = "/box/shared/workflow-mini-chat/after-oled-desktop{,-draft,-tools}.png";
  assert.equal(sharedPaths(pattern)[0].text, pattern);
  assert.equal(sharedPaths("/box/shared/{abc,def}.")[0].path, "{abc,def}");
  assert.deepEqual(sharedPaths("/box/shared /box/shared/a /box/shared/b/ /box/sharedness /box/shared.txt").map(link => link.path), ["", "a", "b/"]);
  assert.equal(sharedPaths("/box/shared/Print notes (2).md", true)[0].path, "Print notes (2).md");
  assert.equal(sharedPaths("/box/shared/a /box/shared/b", true).length, 2);
  const text = "Open /box/shared/*.png and /box/shared/*notes*.md";
  assert.equal(parse(text), `<p>${text}</p>\n`);
});

test("a Markdown link opens only the shared folder, decoding its escapes", () => {
  const href = (destination: string) => /href="([^"]*)"/.exec(parse(`[label](${destination})`))?.[1];
  const path = (destination: string) => sharedLinkPath(href(destination)!.replaceAll("&amp;", "&"));
  assert.equal(path("file:///box/shared/larp-vk/dragon/ROADMAP.json"), "larp-vk/dragon/ROADMAP.json");
  assert.equal(path("/box/shared/design/"), "design/");
  assert.equal(path("file:///box/shared"), "");
  assert.equal(path("file:///box/shared/Print%20notes%20(2).md"), "Print notes (2).md");
  assert.equal(path("</box/shared/café \\_draft & 100%25.md#top>"), "café _draft & 100%.md");
  assert.equal(path("/box/shared/a%23b.md?raw=1"), "a#b.md");
  for (const destination of ["/box/shared/../work/secret", "file:///box/shared/a/%2e%2e/%2E%2E/x", "/box/shared/a%2F..%2F..%2Fx", "/box/shared/./a", "/box/shared/100%.md", "/box/shared/%ff", "/box/work/notes.md", "/box/sharedness"]) {
    assert.equal(path(destination), undefined, destination);
  }
  assert.equal(href("file:///etc/passwd"), "file:///etc/passwd", "the sanitizer strips any other file URL");
  assert.equal(href("file://host/box/shared/a"), "file://host/box/shared/a");
});

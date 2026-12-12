import test from "node:test";
import assert from "node:assert/strict";
import { parse } from "../markdown.ts";
import { sharedPaths } from "./links.ts";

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

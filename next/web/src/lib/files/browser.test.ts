import assert from "node:assert/strict";
import test from "node:test";
import { filePattern } from "./browser.ts";

test("flat brace choices include empty alternatives and stars match ordered literals without overlap", () => {
  const match = filePattern("after-oled-desktop{,-draft,-tools}.png")!;
  for (const suffix of ["", "-draft", "-tools"]) assert.ok(match(`after-oled-desktop${suffix}.png`));
  for (const suffix of ["-before", "-tools-draft", "-draft.png"]) assert.ok(!match(`after-oled-desktop${suffix}.png`));
  assert.ok(filePattern("a*{b,c}*d")!("abcd"));
  assert.ok(filePattern("*x*.txt")!("x.txt"));
  assert.ok(!filePattern("ab*b")!("ab"));
  assert.ok(!filePattern("a*b*b*d")!("abd"));
  assert.ok(!filePattern("*.[ab]")!("a.b"));
  assert.ok(filePattern("*.[ab]")!("a.[ab]"));
  for (const literal of ["file.png", "{one}", "{a,{b,c}}", "{a,b}{c,d}", "*".repeat(513), `{${",".repeat(32)}}`]) assert.equal(filePattern(literal), undefined);
});

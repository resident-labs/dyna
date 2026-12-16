import { test } from "node:test";
import assert from "node:assert/strict";
import { APIError } from "./client.ts";
import { profileChangeFailure, countField, profileChips, ratingKey, profileColumns, profileForSave, profileLabel, profileLine, profileModels, profileRows, profileText, profileWithProvider, providerFilter, replacements, sessionCount, slugName, tokenField, type ProfileSummary } from "./profiles.ts";
import type { Account } from "./contract.gen.ts";

test("saving a profile keeps its hidden limit and allowed models", () => {
  const draft: ProfileSummary = { inUse: 2, name: " quick ", provider: "openai", model: " next-model ", thinking: "high", description: "Notes", taste: 8, diagnostics: 7, intelligence: 9, cost: 6, allowedModels: ["old-model"], maxConcurrent: 3 };
  const saved = profileForSave(draft);
  assert.equal(saved.name, "quick");
  assert.equal("inUse" in saved, false);
  assert.equal(saved.model, "next-model");
  assert.deepEqual(saved.allowedModels, ["old-model", "next-model"]);
  assert.equal(saved.maxConcurrent, 3);
  assert.equal(saved.description, "Notes");
  assert.equal(saved.taste, 8);
});

test("a profile reads as its name and thinking", () => {
  const opus: ProfileSummary = { name: "opus-rewrite", provider: "anthropic", model: "claude-opus-5-5", description: "", taste: 0, diagnostics: 0, intelligence: 0, cost: 0, inUse: 0, thinking: "xhigh" };
  const glm: ProfileSummary = { name: "glm-flash", provider: "openai", model: "openrouter/glm-5.3-flash", description: "", taste: 0, diagnostics: 0, intelligence: 0, cost: 0, inUse: 0, thinking: "off" };
  assert.deepEqual(profileLabel(opus), { name: "Opus Rewrite", detail: "very high thinking" });
  assert.deepEqual(profileLabel(glm), { name: "GLM Flash", detail: "no thinking" });
  assert.equal(slugName("claude-opus-5-5"), "Claude Opus 5.5");
  assert.equal(slugName("terra"), "Terra");
});

test("a removed profile's sessions can move to any other profile, by its shown name", () => {
  const profile = (name: string, thinking: ProfileSummary["thinking"]): ProfileSummary => ({ name, provider: "openai", model: "m", description: "", taste: 0, diagnostics: 0, intelligence: 0, cost: 0, inUse: 0, thinking });
  const list = [profile("opus-rewrite", "xhigh"), profile("glm-flash", "off")];
  assert.deepEqual(replacements(list, "opus-rewrite"), [{ name: "glm-flash", label: "GLM Flash · no thinking" }]);
  assert.deepEqual(replacements(list.slice(0, 1), "opus-rewrite"), []);
  assert.equal(sessionCount(1), "1 session");
  assert.equal(sessionCount(3), "3 sessions");
});

test("a profile can choose any model the proxy routes, custom providers included", () => {
  const account = (provider: string, models?: string[]) => ({ id: provider, provider, label: "", rooms: null, preferred: null, state: "connected", models }) as Account;
  assert.deepEqual(profileModels([
    account("custom-acme", ["custom-acme/local-one"]),
    account("anthropic", ["claude-opus-5-5"]),
    account("antigravity", ["antigravity/claude-opus-5-5-high", "antigravity/gemini-4-neon-xhigh"]),
    account("zai", ["glm-5.3"]),
    account("opencode-go", ["glm-5.3"]),
    account("meta"),
    account("agy", ["gemini-4-neon"]),
    account("vibe", ["mistral-large-4-0"]),
  ]), [
    { id: "antigravity/claude-opus-5-5-high", provider: "anthropic" },
    { id: "antigravity/gemini-4-neon-xhigh", provider: "anthropic" },
    { id: "claude-opus-5-5", provider: "anthropic" },
    { id: "custom-acme/local-one", provider: "openai" },
    { id: "glm-5.3", provider: "openai" },
  ]);
});

test("a listed entry becomes a row, and saving it sends back exactly the listed profile", () => {
  const stored = { name: "text", provider: "openai" as const, model: "m", thinking: "low" as const, description: "d", taste: 1, diagnostics: 2, intelligence: 3, cost: 4, images: false, allowedModels: ["m"], compactTokens: 5, maxConcurrent: 6 };
  const [row] = profileRows([{ profile: stored, inUse: 2 }]);
  assert.equal(row.inUse, 2);
  assert.deepEqual(profileForSave(row), stored);
  assert.deepEqual(profileRows(null), []);
});

const sample = (name: string, more: Partial<ProfileSummary> = {}): ProfileSummary => ({ name, provider: "openai", model: "glm-5.3", description: "", taste: 0, diagnostics: 0, intelligence: 0, cost: 0, inUse: 0, thinking: "low", ...more });

test("context size survives PiG edits independently of compaction and never reaches CLI profiles", () => {
  const profile = sample("flash", { contextWindow: 1_000_000, compactTokens: 900_000 });
  assert.equal(profileForSave(profile).contextWindow, 1_000_000);
  assert.equal(profileForSave(profileWithProvider(profile, "anthropic")).contextWindow, 1_000_000);
  assert.equal(profileForSave({ ...profile, contextWindow: 0 }).compactTokens, 900_000);
  for (const provider of ["mistral", "google"] as const) {
    const draft = profileWithProvider(profile, provider);
    assert.equal(profileForSave(draft).contextWindow, undefined);
    assert.equal(profileWithProvider(draft, "openai").contextWindow, 1_000_000);
  }
});

test("Vibe uses native thinking and never inherits or exports proxy models", () => {
  const proxy = sample("studio", { harness: "pig", accountProvider: "zai", allowedModels: ["glm-5.3"] });
  const vibe = profileWithProvider(proxy, "mistral");
  assert.equal(vibe.harness, "vibe");
  assert.equal(vibe.accountProvider, undefined);
  assert.equal(vibe.thinking, "native");
  assert.equal(profileLabel(vibe).detail, "model default");
  assert.equal(profileLine(vibe, false), "mistral-large-4-0 · default");
  assert.equal(profileLine(vibe, true), "mistral-large-4-0 · model default · not rated");
  assert.match(profileText(vibe), /Mistral Vibe/);
  assert.deepEqual(profileForSave(vibe).allowedModels, ["mistral-large-4-0"]);
  const custom = { ...vibe, model: "other", allowedModels: ["mistral-large-4-0"] };
  assert.deepEqual(profileForSave(custom).allowedModels, ["mistral-large-4-0", "other"]);
  assert.equal(profileForSave({ ...custom, thinking: "high" }).thinking, "high");
  const back = profileWithProvider(custom, "openai");
  assert.equal(back.harness, "pig");
  assert.equal(back.model, "");
  assert.equal(back.thinking, "medium");
  assert.deepEqual(back.allowedModels, []);
  assert.equal(profileWithProvider(vibe, "google").harness, "agy");
});

test("maximum thinking is displayed and preserved when saving", () => {
  const profile = sample("luna", { thinking: "max" });
  assert.equal(profileLabel(profile).detail, "maximum thinking");
  assert.equal(profileLine(profile, false), "glm-5.3 · maximum");
  assert.equal(profileLine(profile, true), "glm-5.3 · maximum thinking · not rated");
  assert.equal(profileForSave(profile).thinking, "max");
});

test("the chips are All, In use and Not rated, and a profile with any rating is rated", () => {
  assert.deepEqual(profileChips.map(chip => chip.label), ["All", "In use", "Not rated"]);
  const [, inUse, unrated] = profileChips;
  assert.equal(inUse.test!(sample("a", { inUse: 1 })), true);
  assert.equal(inUse.test!(sample("a", { inUse: 2 })), true);
  assert.equal(inUse.test!(sample("a")), false);
  assert.equal(unrated.test!(sample("a")), true);
  assert.equal(unrated.test!(sample("a", { cost: 3 })), false);
});

test("every column sorts: the name by its text, the values by number, unset lowest", () => {
  assert.deepEqual(profileColumns.map(column => column.label), ["Name", "Taste", "Diag.", "Intel.", "Thrift", "At once", "In use"]);
  for (const column of profileColumns) assert.ok(column.compare, column.id);
  const list = [sample("b", { taste: 7, maxConcurrent: 2, inUse: 1 }), sample("a", { taste: 9 }), sample("c", { taste: 0, maxConcurrent: 4 })];
  const order = (id: string) => [...list].sort(profileColumns.find(column => column.id === id)!.compare!).map(profile => profile.name);
  assert.deepEqual(order("name"), ["a", "b", "c"]);
  assert.deepEqual(order("taste"), ["c", "b", "a"]);
  assert.deepEqual(order("maxConcurrent"), ["a", "b", "c"]);
  assert.deepEqual(order("inUse"), ["a", "c", "b"]);
  // Descending is the reverse, so an unset value comes last.
  const down = [...list].sort((a, b) => -profileColumns.find(column => column.id === "maxConcurrent")!.compare!(a, b)).map(profile => profile.name);
  assert.deepEqual(down, ["c", "b", "a"]);
});

test("the provider filter keeps one provider's profiles, or every one", () => {
  assert.equal(providerFilter(""), undefined);
  assert.equal(providerFilter("anthropic")!(sample("a", { provider: "anthropic" })), true);
  assert.equal(providerFilter("anthropic")!(sample("a")), false);
});

test("a row reads as model and thinking, and a narrow row adds not rated and in use", () => {
  const profile = sample("glm", { model: "openrouter/glm-5.3", thinking: "xhigh", inUse: 3 });
  assert.equal(profileLine(profile, false), "openrouter/glm-5.3 · very high");
  assert.equal(profileLine(sample("x", { thinking: "off" }), false), "glm-5.3 · no thinking");
  assert.equal(profileLine(profile, true), "openrouter/glm-5.3 · very high thinking · not rated · 3 in use");
  assert.equal(profileLine(sample("x", { taste: 4 }), true), "glm-5.3 · low thinking");
  // The search finds a profile by its name, its model or its provider as shown.
  assert.match(profileText(profile), /glm.*openrouter\/glm-5\.3.*OpenAI-compatible/);
});

test("a rating's keys step it within 0 to 10, jump to the ends, and clear it", () => {
  assert.equal(ratingKey("ArrowRight", 0), 1);
  assert.equal(ratingKey("ArrowUp", 10), 10);
  assert.equal(ratingKey("ArrowLeft", 1), 0);
  assert.equal(ratingKey("ArrowDown", 0), 0);
  assert.equal(ratingKey("PageUp", 9), 10);
  assert.equal(ratingKey("PageDown", 2), 0);
  assert.equal(ratingKey("Home", 6), 1);
  assert.equal(ratingKey("End", 2), 10);
  assert.equal(ratingKey("Backspace", 7), 0);
  assert.equal(ratingKey("Delete", 7), 0);
  assert.equal(ratingKey("Tab", 7), undefined);
  assert.equal(ratingKey("5", 7), undefined);
});

test("a typed count keeps its digits and stays a number the engine takes", () => {
  assert.equal(countField("1,200"), 1200);
  assert.equal(countField(""), 0);
  assert.equal(countField("99999999999999999999"), 2 ** 31 - 1);
});

test("token counts accept grouped digits, default on blank or zero, and reject lossy input", () => {
  for (const text of ["", "  ", "0"]) assert.equal(tokenField(text), 0);
  for (const text of ["1000000", " 1,000,000 "]) assert.equal(tokenField(text), 1_000_000);
  for (const text of ["1M", "1.5", "-100", "10,00", "1e6", "9007199254740993"]) assert.equal(tokenField(text), undefined);
});

test("a refused profile change shows the engine's words, and only a failure with none says to try again", () => {
  const refusal = "agy runs only on host hermeslab";
  assert.equal(profileChangeFailure(new APIError({ code: "conflict", message: refusal })), refusal);
  assert.equal(profileChangeFailure(new APIError({ code: "invalid", message: "profile gone" })), "profile gone");
  assert.equal(profileChangeFailure(new APIError({ code: "conflict", message: "" })), "The profile did not change. Try again.");
  assert.equal(profileChangeFailure(new APIError({ code: "unavailable", message: "The engine is not reachable." })), "The profile did not change. Try again.");
  assert.equal(profileChangeFailure(new TypeError("fetch failed")), "The profile did not change. Try again.");
});

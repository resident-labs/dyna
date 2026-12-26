import { test } from "node:test";
import assert from "node:assert/strict";
import { providerSwitch, activationWarning, switchProblem, accountChips, accountChoiceName, accountChoiceNote, accountItems, accountLine, accountPath, accountPaused, accountPauseText, accountPill, addProviderError, formatResumeTime, invalidInput, loginUnfinished, pasteFailure, pollFailure, labelRefusal, parseModelIDs, providerChoices, removalPrompt,
  reconnectUnavailable, renewalNote, resumeProblem, roomChoices, usageHint, usageNote, type AccountItem } from "./accounts.ts";
import { clock } from "./feed.ts";
import { APIError } from "./client.ts";
import type { Account, AccountProviderInfo, AccountUsage, ErrorCode, RoomSummary, UsageWindow } from "./contract.gen.ts";

const now = Date.parse("2026-11-03T12:00:00Z");
const claude: AccountProviderInfo = { id: "anthropic", displayName: "Claude", connectMethod: "oauth", connectFlow: "callback" };
const chatgpt: AccountProviderInfo = { id: "openai", displayName: "ChatGPT", connectMethod: "oauth", connectFlow: "callback" };
const deepseek: AccountProviderInfo = { id: "deepseek", displayName: "DeepSeek", connectMethod: "key", connectFlow: "key" };
const acct = (id: string, over: Partial<Account> = {}): Account => ({ id, provider: "anthropic", label: id, rooms: null, preferred: null, state: "connected", ...over });
const win = (usedPercent: number, kind: UsageWindow["kind"] = "five_hour", model?: string): UsageWindow =>
  ({ name: kind + (model ?? ""), kind, model, usedPercent, seconds: kind === "weekly" ? 604800 : 18000, resetsAt: "2026-11-03T15:00:00Z" });
const use = (accountId: string, over: Partial<AccountUsage> = {}): AccountUsage => ({ accountId, provider: "claude", label: accountId, windows: null, active: true, cause: "", ...over });
const item = (account: Account, usage?: AccountUsage): AccountItem => ({ account, provider: claude, providerName: claude.displayName, name: account.label, usage });

test("a provider switch offers connected and unchecked accounts, never signed-out, failed, a first activation or an in-flight switch", () => {
  const items = accountItems([
    acct("a"), acct("b"), acct("x", { provider: "openai" }),
    acct("old", { state: "sign_in_expired" }), acct("soon", { state: "sign_in_needed" }),
    acct("bad", { state: "failed" }), acct("unchecked", { state: "unknown" }),
  ], [claude, chatgpt], []);
  const current = { provider: claude.id, account: "a" };
  const active = providerSwitch({ ...current, state: "active" }, items, [claude]);
  assert.deepEqual(active.choices, [{ id: "b", name: "b" }, { id: "unchecked", name: "unchecked" }]);
  assert.equal(active.hasOther, true);
  assert.equal(active.unavailableReason, undefined);
  const held = providerSwitch({ ...current, state: "held" }, items, [claude]);
  assert.equal(held.initial.id, "a");
  assert.deepEqual(held.choices.map(choice => choice.id), ["a", "b", "unchecked"]);
  assert.equal(providerSwitch({ ...current, state: "held", target: "b" }, items, [claude]).initial.id, "b");
  assert.deepEqual(providerSwitch({ provider: claude.id, state: "held" }, items, [claude]).choices, []);
  for (const state of ["draining", "switching"] as const) {
    assert.deepEqual(providerSwitch({ ...current, state, target: "b" }, items, [claude]).choices, []);
  }
});

test("providerSwitch reports hasOther and unavailableReason when all candidates are ineligible", () => {
  const solo = providerSwitch({ provider: deepseek.id, state: "active", account: "d1" }, accountItems([acct("d1", { provider: "deepseek" })], [deepseek], []), [deepseek]);
  assert.equal(solo.hasOther, false);
  assert.equal(solo.unavailableReason, undefined);

  // Unknown standby is eligible; unknown standby with a quota hold is excluded and blockedByQuota.
  const unknownQuota = providerSwitch(
    { provider: chatgpt.id, state: "active", account: "o1" },
    accountItems([acct("o1", { provider: "openai" }), acct("o2", { provider: "openai", state: "unknown", pauseReason: "quota_reached" })], [chatgpt], []),
    [chatgpt],
  );
  assert.deepEqual(unknownQuota.choices, []);
  assert.equal(unknownQuota.hasOther, true);
  assert.equal(unknownQuota.blockedByQuota, true);
  assert.equal(unknownQuota.unavailableReason, "Clear a quota hold to switch");

  // Current account being quota-held does not mask that the only other account needs sign-in.
  const currentQuotaExpiredOther = providerSwitch(
    { provider: chatgpt.id, state: "active", account: "o1" },
    accountItems([acct("o1", { provider: "openai", pauseReason: "quota_reached" }), acct("o2", { provider: "openai", state: "sign_in_expired" })], [chatgpt], []),
    [chatgpt],
  );
  assert.equal(currentQuotaExpiredOther.blockedByQuota, false);
  assert.equal(currentQuotaExpiredOther.hasOther, true);
  assert.equal(currentQuotaExpiredOther.unavailableReason, "Sign in to switch");

  const signInNeeded = providerSwitch(
    { provider: chatgpt.id, state: "active", account: "o1" },
    accountItems([acct("o1", { provider: "openai" }), acct("o2", { provider: "openai", state: "sign_in_needed" })], [chatgpt], []),
    [chatgpt],
  );
  assert.deepEqual(signInNeeded.choices, []);
  assert.equal(signInNeeded.unavailableReason, "Sign in to switch");

  const failedOther = providerSwitch(
    { provider: chatgpt.id, state: "active", account: "o1" },
    accountItems([acct("o1", { provider: "openai" }), acct("o2", { provider: "openai", state: "failed" })], [chatgpt], []),
    [chatgpt],
  );
  assert.deepEqual(failedOther.choices, []);
  assert.equal(failedOther.unavailableReason, "No other account ready");

  // Held recovery preserves retry wording and allows unknown targets.
  const heldUnknown = providerSwitch(
    { provider: chatgpt.id, state: "held", account: "o1" },
    accountItems([acct("o1", { provider: "openai", state: "unknown" })], [chatgpt], []),
    [chatgpt],
  );
  assert.deepEqual(heldUnknown.choices, [{ id: "o1", name: "o1" }]);
  assert.equal(heldUnknown.hasOther, false);

  const heldExpired = providerSwitch(
    { provider: chatgpt.id, state: "held", account: "o1" },
    accountItems([acct("o1", { provider: "openai", state: "sign_in_expired" })], [chatgpt], []),
    [chatgpt],
  );
  assert.equal(heldExpired.unavailableReason, "Sign in to retry");

  const heldFailed = providerSwitch(
    { provider: chatgpt.id, state: "held", account: "o1" },
    accountItems([acct("o1", { provider: "openai", state: "failed" })], [chatgpt], []),
    [chatgpt],
  );
  assert.equal(heldFailed.unavailableReason, "No connected account");
});

test("imported Vibe accounts have a name and switch within Vibe without a connect flow", () => {
  const items = accountItems([acct("a"), acct("v1", { provider: "vibe", active: true }), acct("v2", { provider: "vibe" })], [claude], []);
  assert.equal(items[1].provider, undefined);
  assert.equal(items[1].providerName, "Mistral Vibe");
  assert.equal(accountLine(items[1]), "In use");
  assert.equal(accountLine(items[2]), "Stored, not in use");
  const review = providerSwitch({ provider: "vibe", state: "active", account: "v1" }, items, [claude]);
  assert.equal(review.name, "Mistral Vibe");
  assert.deepEqual(review.choices, [{ id: "v2", name: "v2" }]);
});

test("switch impact includes box and conversation conflicts, even without a session hold", () => {
  const session = { session: "s", room: "r", name: "root", profile: "astra" };
  assert.equal(activationWarning(session), "");
  assert.match(activationWarning({ ...session, hold: "runtime_inactive" }), /runtime.*inactive/);
  assert.match(activationWarning({ ...session, legacyBox: true }), /box needs replacing/);
  assert.match(activationWarning({ ...session, hold: "pin_conflict", stranded: true }), /pinned.*same box/);
});

test("a session's Account row says what is chosen and when it fell back", () => {
  assert.equal(accountChoiceName({ choices: [] }), "Automatic");
  assert.equal(accountChoiceName({ account: "a", label: "pipsqueak.tasks", choices: [] }), "pipsqueak.tasks");
  assert.equal(accountChoiceName({ account: "gone", issue: "removed", choices: [] }), "Removed account");
  assert.equal(accountChoiceNote(), "");
  assert.equal(accountChoiceNote("spent"), "Limit reached. Using Automatic.");
  assert.equal(accountChoiceNote("signed_out"), "Signed out. Using Automatic.");
  assert.equal(accountChoiceNote("removed"), "Removed. Using Automatic.");
  assert.equal(accountChoiceNote("unavailable"), "Unavailable right now. Using Automatic.");
});

test("accounts group by provider in the catalog's order, problems first, then by label in any case", () => {
  const items = accountItems([
    acct("b", { label: "beta" }), acct("o", { provider: "openai", label: "Zed" }), acct("A", { label: "Alpha" }),
    acct("low", { label: "zulu", state: "quota_low" }), acct("exp", { label: "yankee", state: "sign_in_expired" }), acct("m", { provider: "meta", label: "Meta one" }),
  ], [claude, chatgpt], [use("A")]);
  assert.deepEqual(items.map(each => each.account.id), ["exp", "low", "A", "b", "o", "m"]);
  assert.equal(items.find(each => each.account.id === "A")?.usage?.accountId, "A");
  assert.equal(items.find(each => each.account.id === "b")?.usage, undefined);
  // A provider the catalog does not know still lists, last, under its own ID.
  assert.equal(items[5].provider, undefined);
  assert.equal(items[5].name, "Meta one");
});

test("an account without a label is named by its provider and its place there", () => {
  const items = accountItems([acct("x", { label: "" }), acct("y", { label: "" }), acct("z", { provider: "meta", label: "" })], [claude], []);
  assert.deepEqual(items.map(each => each.name), ["Claude account 1", "Claude account 2", "meta account 1"]);
});

test("chips count sign-ins to renew and accounts limited to rooms", () => {
  const items = [item(acct("a", { state: "sign_in_expired" })), item(acct("b", { rooms: ["r1"] })), item(acct("c", { rooms: [] })), item(acct("d", { state: "quota_low", rooms: ["r1", "r2"] })),
    item(acct("e", { state: "sign_in_needed", signInBy: "2026-11-03T18:38:00Z" }))];
  const count = (id: string) => items.filter(accountChips.find(chip => chip.id === id)?.test ?? (() => true)).length;
  assert.deepEqual(accountChips.map(chip => chip.label), ["All", "Needs sign-in", "Limited to rooms"]);
  assert.equal(count("all"), 5);
  assert.equal(count("expired"), 2);
  assert.equal(count("limited"), 2);
});

test("only a sign-in to renew and low usage get a pill", () => {
  assert.deepEqual(accountPill(acct("a", { state: "sign_in_expired" })), { tone: "error", label: "Sign-in expired" });
  const by = "2026-11-03T18:38:00Z";
  assert.deepEqual(accountPill(acct("a", { state: "sign_in_needed", signInBy: by })), { tone: "warning", label: `Sign in again before ${clock(by)}` });
  assert.deepEqual(accountPill(acct("a", { state: "sign_in_needed" })), { tone: "warning", label: "Sign in again" });
  assert.deepEqual(accountPill(acct("a", { state: "quota_low" })), { tone: "warning", label: "Low usage" });
  for (const state of ["connected", "unknown", "failed"] as const) assert.equal(accountPill(acct("a", { state })), undefined);
});

test("a refused renewal says when and what the proxy read", () => {
  const at = "2026-11-03T14:38:00Z";
  assert.equal(renewalNote(acct("a")), undefined);
  assert.equal(renewalNote(acct("a", { renewalError: { code: "refresh_token_expired", httpStatus: 400, at } })), `Renewal refused at ${clock(at)}: refresh_token_expired (HTTP 400)`);
  assert.equal(renewalNote(acct("a", { renewalError: { code: "refresh_failed" } })), "Renewal failed, retrying: refresh_failed");
});

test("a row's line is its rooms and one value for its state", () => {
  assert.equal(accountLine(item(acct("a"))), "Every room");
  assert.equal(accountLine(item(acct("a", { rooms: ["r1"] }))), "1 room");
  assert.equal(accountLine(item(acct("a", { rooms: ["r1"], preferred: ["r1"], state: "unknown" }))), "1 room · preferred by 1 room · not checked yet");
  assert.equal(accountLine(item(acct("a", { rooms: ["r1", "r2"], state: "unknown" }))), "2 rooms · not checked yet");
  assert.equal(accountLine(item(acct("a", { state: "failed" }))), "Every room · usage unread");
  assert.equal(accountLine(item(acct("a"), use("a", { cause: "insufficient_balance", balances: [{ currency: "USD", amount: "0.00" }] })), now), "Every room · Out of credit");
  assert.equal(accountLine(item(acct("a"), use("a", { balances: [{ currency: "CNY", amount: "110.00" }] }))), "Every room · 110.00 CNY");
});

test("a row's usage hint is a bar for each of three windows and the peak of them all", () => {
  const hint = usageHint(item(acct("a"), use("a", { windows: [win(40), win(89.6, "weekly"), win(12, "monthly"), win(95, "other")] })), now);
  assert.deepEqual(hint?.bars.map(bar => [bar.label, bar.percent, bar.busy]), [["5-hour", 40, false], ["Weekly", 90, true], ["Monthly", 12, false]]);
  assert.equal(hint?.peak, 95);
  // The highest window need not be the first or the last.
  assert.equal(usageHint(item(acct("a"), use("a", { windows: [win(10), win(70, "weekly"), win(30, "monthly")] })), now)?.peak, 70);
  assert.equal(usageHint(item(acct("a"), use("a", { windows: [win(89.4)] })), now)?.bars[0].busy, false);
});

test("accounts shows both Antigravity pools at a glance, including the unused pool", () => {
  const windows: UsageWindow[] = [
    { ...win(0, "other", "Claude and GPT-OSS models"), seconds: 0, models: ["claude-opus-5-5-high", "gpt-oss-120b-medium"] },
    { ...win(0.94, "other", "Gemini models"), seconds: 0, models: ["gemini-3-flash", "gemini-3.1-flash-lite"] },
  ];
  const antigravity = item(acct("ultra", { provider: "antigravity" }), use("ultra", { provider: "antigravity", windows }));
  assert.deepEqual(usageHint(antigravity, now), {
    bars: [{ label: "Claude and GPT-OSS models", percent: 0, busy: false }, { label: "Gemini models", percent: 1, busy: false }],
    peak: 1,
  });
});

test("no usage hint for an expired sign-in, a usage cause, or no windows", () => {
  const windows = [win(40)];
  assert.equal(usageHint(item(acct("a", { state: "sign_in_expired" }), use("a", { windows })), now), undefined);
  assert.equal(usageHint(item(acct("a"), use("a", { windows, cause: "sign_in_expired" })), now), undefined);
  assert.equal(usageHint(item(acct("a"), use("a", { windows, cause: "insufficient_balance" })), now), undefined);
  assert.equal(usageHint(item(acct("a"), use("a", { balances: [{ currency: "USD", amount: "3" }] })), now), undefined);
  assert.equal(usageHint(item(acct("a")), now), undefined);
});

test("the detail says why an account shows no usage", () => {
  assert.equal(usageNote(item(acct("a", { state: "sign_in_expired" }), use("a", { windows: [win(10)] }))), "Limits show once it is signed in again.");
  assert.equal(usageNote(item(acct("a", { state: "unknown" }))), "Not checked yet.");
  assert.equal(usageNote(item(acct("a", { state: "failed" }))), "Usage could not be read.");
  assert.equal(usageNote(item(acct("a"), use("a", { cause: "insufficient_balance" }))), "Out of credit: top up this account");
  assert.equal(usageNote(item(acct("a"))), "This provider reports no usage limits.");
  assert.equal(usageNote(item(acct("a"), use("a", { windows: [win(10)] }))), undefined);
  assert.equal(usageNote(item(acct("a"), use("a", { balances: [{ currency: "USD", amount: "3" }] }))), undefined);
});

test("providers list plan sign-ins, then codes, then ten keys until a search or Show more", () => {
  const keys: AccountProviderInfo[] = Array.from({ length: 12 }, (_, i) => ({ ...deepseek, displayName: `Key ${i}` }));
  const device: AccountProviderInfo = { ...claude, id: "kimi", displayName: "Kimi", connectFlow: "device" };
  const all = [...keys, device, claude];
  const shut = providerChoices(all, "", false);
  assert.deepEqual(shut.items.slice(0, 3).map(p => p.displayName), ["Claude", "Kimi", "Key 0"]);
  assert.equal(shut.items.length, 12);
  assert.equal(shut.more, 2);
  assert.equal(providerChoices(all, "", true).items.length, 14);
  assert.deepEqual(providerChoices(all, "KEY 11", false), { items: [keys[11]], more: 0 });
  assert.deepEqual(providerChoices(all, "  ", false).more, 2);
});

test("the rooms picker shows the chosen first, searches in any case, and counts the rest past the cap", () => {
  const room = (id: string, name: string) => ({ id, name }) as RoomSummary;
  const rooms = [room("1", "alpha"), room("2", "Beta"), room("3", "gamma"), room("4", "beta-two")];
  assert.deepEqual(roomChoices(rooms, ["3"], "", 60).items.map(r => r.id), ["3", "1", "2", "4"]);
  assert.deepEqual(roomChoices(rooms, ["4"], "BETA", 60), { items: [rooms[3], rooms[1]], more: 0 });
  assert.deepEqual(roomChoices(rooms, [], "", 2), { items: [rooms[0], rooms[1]], more: 2 });
  assert.deepEqual(roomChoices(rooms, [], "", 4).more, 0);
  assert.deepEqual(roomChoices(rooms, [], "", 3).more, 1);
});

test("search unfolds matching API key providers", () => {
  const providers: AccountProviderInfo[] = Array.from({ length: 12 }, (_, i) => ({ id: "anthropic", displayName: `Provider ${i}`, connectMethod: "key", connectFlow: "key" }));
  assert.equal(providerChoices(providers, "", false).more, 2);
  assert.equal(providerChoices(providers, "provider 11", false).items[0].displayName, "Provider 11");
});

test("only the typed unavailable error offers remove and add again", () => {
  assert.equal(reconnectUnavailable(new APIError({ code: "reconnect_unavailable", message: "unavailable" })), true);
  assert.equal(reconnectUnavailable(new APIError({ code: "unavailable", message: "offline" })), false);
  assert.equal(reconnectUnavailable(new Error("reconnect_unavailable")), false);
});

test("only the engine's refusal asks for a different label", () => {
  assert.equal(labelRefusal(new APIError({ code: "invalid", message: "invalid account label" })), "Use 1 to 128 characters, without @.");
  assert.equal(labelRefusal(new APIError({ code: "unavailable", message: "offline" })), "The label was not saved. Try again.");
  assert.equal(labelRefusal(new Error("invalid")), "The label was not saved. Try again.");
});

test("removal says what Dyna deletes for each connection method", () => {
  assert.equal(removalPrompt("key"), "Dyna deletes its key where Dyna runs.");
  assert.equal(removalPrompt("oauth"), "Dyna deletes its sign-in where Dyna runs.");
});

test("an account's link carries its ID as the list page's one item", () => {
  assert.equal(accountPath("a/b"), "/settings/accounts/a%2Fb");
});
test("reads model IDs from lines or commas, once each", () => {
  assert.deepEqual(parseModelIDs("one, two\n three,one\n"), ["one", "two", "three"]);
  assert.deepEqual(parseModelIDs("  "), []);
});

test("says what to fix when a new provider is refused", () => {
  const refusal = (code: ErrorCode) => new APIError({ code, message: "" });
  assert.match(addProviderError(refusal("models_unavailable")), /model IDs/);
  assert.match(addProviderError(refusal("invalid")), /name and address/);
  assert.match(addProviderError(new Error("network")), /Try again/);
});

test("labels that end in numbers sort by number, as Claude 9 before Claude 10", () => {
  const items = accountItems([acct("a", { label: "Claude 10" }), acct("b", { label: "claude 9" }), acct("c", { label: "Claude 2" })], [claude], []);
  assert.deepEqual(items.map(each => each.account.label), ["Claude 2", "claude 9", "Claude 10"]);
});

test("accounts of providers the catalog does not know stay grouped by provider, after the known ones", () => {
  const items = accountItems([acct("m1", { provider: "meta", label: "a" }), acct("k1", { provider: "kimi", label: "b" }), acct("c", { label: "z" }),
    acct("m2", { provider: "meta", label: "c" }), acct("k2", { provider: "kimi", label: "d" })], [claude], []);
  assert.deepEqual(items.map(each => each.account.id), ["c", "k1", "k2", "m1", "m2"]);
});

test("a search shows every key provider it matches, past the ten", () => {
  const keys: AccountProviderInfo[] = Array.from({ length: 12 }, (_, i) => ({ ...deepseek, displayName: `Key ${i}` }));
  const found = providerChoices([claude, ...keys], "key", false);
  assert.equal(found.items.length, 12);
  assert.equal(found.more, 0);
});

test("Add offers the Antigravity code sign-in after the plan and device ones and before keys", () => {
  const agy: AccountProviderInfo = { id: "agy", displayName: "Antigravity", connectMethod: "oauth", connectFlow: "code" };
  assert.deepEqual(providerChoices([deepseek, agy, claude], "", false).items.map(p => p.displayName), ["Claude", "Antigravity", "DeepSeek"]);
});

test("only a typed invalid error reads as a refused paste", () => {
  assert.equal(invalidInput(new APIError({ code: "invalid", message: "that is not the code for this sign-in" })), true);
  assert.equal(invalidInput(new APIError({ code: "unavailable", message: "offline" })), false);
  assert.equal(invalidInput(new Error("invalid")), false);
});

test("a late paste to an Antigravity sign-in that ended gives the fixed message and no Finish; an invalid paste stays editable", () => {
  const late = pasteFailure("code", new APIError({ code: "not_found", message: "no such sign-in is waiting" }));
  assert.deepEqual(late, { text: loginUnfinished, ended: true });
  const invalid = pasteFailure("code", new APIError({ code: "invalid", message: "that is not the code for this sign-in" }));
  assert.equal(invalid.ended, false);
  assert.match(invalid.text, /not the code for this sign-in/);
  assert.deepEqual(pasteFailure("callback", new APIError({ code: "not_found", message: "x" })), { text: "Could not finish sign-in. Try again.", ended: false });
});

test("a status poll that fails for an Antigravity sign-in gives the fixed message, not a retry hint", () => {
  assert.equal(pollFailure("code"), loginUnfinished);
  assert.equal(pollFailure("device"), "Could not reach the service. Try again.");
  assert.match(loginUnfinished, /stop and tell the council/);
});

test("Antigravity distinguishes stored, active and missing sign-ins", () => {
  const base = acct("agy_a", { provider: "agy", label: "Second" });
  assert.equal(accountPill(base), undefined);
  assert.deepEqual(accountPill({ ...base, active: true }), { tone: "working", label: "Active" });
  assert.equal(accountLine(item(base)), "Stored, not in use");
  assert.equal(accountLine(item({ ...base, active: true })), "In use");
  assert.equal(accountLine(item({ ...base, state: "sign_in_expired" })), "Sign-in expired");
});

test("a failed provider switch shows the engine's reason", () => {
  assert.equal(switchProblem(new APIError({ code: "conflict", message: "Another switch is running" })), "Another switch is running");
  assert.match(switchProblem(new Error("x")), /Try again/);
});

test("formatResumeTime shows HH:MM UTC on the same UTC day and includes the date for multi-day limits", () => {
  assert.equal(formatResumeTime("2026-11-03T15:05:00Z", now), "15:05 UTC");
  assert.equal(formatResumeTime("2026-11-07T07:36:00Z", now), "Nov 7, 07:36 UTC");
});

test("paused and limited accounts show Try again metadata, while signed-out accounts stay reconnect-only", () => {
  const limitedAgy = item(acct("agy1", { provider: "agy", active: true, limitedUntil: "2026-11-07T07:36:00Z", pauseReason: "quota_reached" }));
  assert.equal(accountPaused(limitedAgy, now), true);
  assert.deepEqual(accountPill(limitedAgy.account, undefined, now), { tone: "warning", label: "Limited" });
  assert.equal(accountPauseText(limitedAgy, now), "Quota reached · eligible to try again Nov 7, 07:36 UTC");
  assert.equal(accountLine(limitedAgy, now), "Quota reached · eligible to try again Nov 7, 07:36 UTC");

  const pausedAgy = item(acct("agy2", { provider: "agy", pauseReason: "unavailable" }));
  assert.equal(accountPaused(pausedAgy, now), true);
  assert.deepEqual(accountPill(pausedAgy.account, undefined, now), { tone: "warning", label: "Paused" });
  assert.equal(accountPauseText(pausedAgy, now), "Paused after an error");

  const spentClaude = item(acct("c1"), use("c1", { windows: [{ ...win(100, "weekly"), resetsAt: "2026-11-08T09:15:00Z" }] }));
  assert.equal(accountPaused(spentClaude, now), true);
  assert.deepEqual(accountPill(spentClaude.account, spentClaude.usage, now), { tone: "warning", label: "Limited" });
  assert.equal(accountPauseText(spentClaude, now), "Limit reached · eligible to try again Nov 8, 09:15 UTC");

  const signedOut = item(acct("c2", { state: "sign_in_expired", limitedUntil: "2026-11-07T07:36:00Z", pauseReason: "cooldown" }));
  assert.equal(accountPaused(signedOut, now), false);
  assert.deepEqual(accountPill(signedOut.account, undefined, now), { tone: "error", label: "Sign-in expired" });

  assert.match(resumeProblem(new APIError({ code: "conflict", message: "signed out" }), signedOut.account), /Sign in again/);
  assert.match(resumeProblem(new Error("network"), pausedAgy.account), /Try again/);
});

test("an inactive account with a confirmed quota hold can be cleared without a reset clock, not switched to", () => {
  const limited = item(acct("other", { active: false, pauseReason: "quota_reached" }));
  assert.equal(accountPaused(limited, now), true);
  assert.equal(accountLine(limited, now), "Quota reached · No reset time reported");
  assert.equal(usageNote(limited), undefined);
  assert.deepEqual(accountPill(limited.account, undefined, now), { tone: "warning", label: "Limited" });
  assert.match(resumeProblem(new Error("network"), limited.account), /clear the quota hold/);
  const held = providerSwitch({ provider: claude.id, state: "held", account: "other" }, [limited], [claude]);
  assert.deepEqual(held.choices, []);
  assert.equal(held.blockedByQuota, true);
  const meterOnly = item(acct("meter"), use("meter", { windows: [win(100)] }));
  const choices = providerSwitch({ provider: claude.id, state: "active", account: "work" }, [limited, meterOnly], [claude]).choices;
  assert.deepEqual(choices.map(choice => choice.id), ["meter"]);
  assert.equal(accountPaused(item({ ...limited.account, state: "sign_in_expired" }), now), false);
});

import type { Account, AccountProviderInfo, AccountUsage, ConnectFlow, ConnectMethod, RoomSummary, SessionAccountIssue, SessionAccountResponse, AgySwitch, AgyResumedRoom } from "./contract.gen.ts";
import { APIError } from "./client.ts";
import type { Chip } from "./settings-list.ts";
import { balancesText, causeText, visibleWindows, windowMeter } from "./usage.ts";
import { clock } from "./feed.ts";

// An account as Settings > Accounts lists it (spec 5.13): its provider from the catalog, which an account of a
// provider the catalog no longer has lacks, its name on screen, and its usage from accounts.quota when that has it.
export type AccountItem = { account: Account; provider?: AccountProviderInfo; name: string; usage?: AccountUsage };

// An account whose renewal was refused: it still serves until its token ends (sign_in_needed), or it has ended.
export const needsSignIn = (account: Account) => account.state === "sign_in_needed" || account.state === "sign_in_expired";

// Every account by provider in the catalog's order, an unknown provider last; in a provider one that needs a sign-in first,
// then low usage, then by label, its numbers as numbers. An account without a label is named by its provider and its place there.
export function accountItems(accounts: readonly Account[], providers: readonly AccountProviderInfo[], usage: readonly AccountUsage[]): AccountItem[] {
  const place = (account: Account) => { const index = providers.findIndex(p => p.id === account.provider); return index < 0 ? providers.length : index; };
  const rank = (account: Account) => needsSignIn(account) ? 0 : account.state === "quota_low" ? 1 : 2;
  const sorted = [...accounts].sort((a, b) => place(a) - place(b) || a.provider.localeCompare(b.provider) || rank(a) - rank(b) || a.label.localeCompare(b.label, undefined, { numeric: true }));
  const seen = new Map<string, number>();
  return sorted.map(account => {
    const provider = providers.find(p => p.id === account.provider);
    const nth = (seen.get(account.provider) ?? 0) + 1;
    seen.set(account.provider, nth);
    return { account, provider, name: account.label || `${provider?.displayName ?? account.provider} account ${nth}`, usage: usage.find(u => u.accountId === account.id) };
  });
}

export const accountChips: Chip<AccountItem>[] = [
  { id: "all", label: "All" },
  { id: "expired", label: "Needs sign-in", test: item => needsSignIn(item.account) },
  { id: "limited", label: "Limited to rooms", test: item => !!item.account.rooms?.length },
];

// The typed alerts are the only colored account states (spec 5.12).
export function accountPill(account: Account): { tone: "error" | "warning" | "working"| "warning"; label: string } | undefined {
  if (account.state === "sign_in_expired") return { tone: "error", label: "Sign-in expired" };
  if (account.state === "sign_in_needed") return { tone: "warning", label: account.signInBy ? `Sign in again before ${clock(account.signInBy)}` : "Sign in again" };
  if (account.state === "quota_low") return { tone: "warning", label: "Low usage" };
  if (account.active) return { tone: "working", label: "Active" };
  return undefined;
}

// A row's second line: the rooms it serves and those that prefer it, then one value for a state the row's bars cannot show.
export function accountLine({ account, usage }: AccountItem): string {
  // An added Antigravity account has no rooms, usage or models of its own: it is the one every agy session uses, or it is stored.
  if (account.provider === "agy") return account.active ? "Used by every Antigravity session" : "Stored, not in use";
  const count = (n: number) => `${n.toLocaleString("en")} ${n === 1 ? "room" : "rooms"}`;
  const n = account.rooms?.length ?? 0, preferred = account.preferred?.length ?? 0;
  const rooms = (n ? count(n) : "Every room") + (preferred ? ` · preferred by ${count(preferred)}` : "");
  const state = account.state === "unknown" ? "not checked yet" : account.state === "failed" ? "usage unread"
    : usage?.cause === "insufficient_balance" ? "out of credit" : usage?.balances?.length ? balancesText(usage.balances) : "";
  return state ? `${rooms} · ${state}` : rooms;
}

// The last refused renewal in words, such as "Renewal refused at 2:38 PM: refresh_token_expired (HTTP 400)"; none without one.
export function renewalNote(account: Account): string | undefined {
  const failure = account.renewalError;
  if (!failure) return undefined;
  const status = failure.httpStatus ? ` (HTTP ${failure.httpStatus})` : "";
  return `${failure.at ? `Renewal refused at ${clock(failure.at)}` : "Renewal failed, retrying"}: ${failure.code || "unknown error"}${status}`;
}

const expired = ({ account, usage }: AccountItem) => account.state === "sign_in_expired" || usage?.cause === "sign_in_expired";

// A row's usage at a glance: a bar for each of the first three windows, warm as Home's tiles are, and the highest
// percent used of all of them. An expired sign-in or any usage cause has no reading to trust, so it gets none.
export function usageHint(item: AccountItem, now: number): { bars: { label: string; percent: number; busy: boolean }[]; peak: number } | undefined {
  if (expired(item) || item.usage?.cause) return undefined;
  const meters = visibleWindows(item.usage?.windows ?? []).map(w => windowMeter(w, now));
  if (!meters.length) return undefined;
  return { bars: meters.slice(0, 3).map(({ label, percent, busy }) => ({ label, percent, busy })), peak: Math.max(...meters.map(m => m.percent)) };
}

// Why an account's detail shows no meter and no balance; none when it shows one.
export function usageNote(item: AccountItem): string | undefined {
  if (expired(item)) return "Limits show once it is signed in again.";
  if (item.account.state === "unknown") return "Not checked yet.";
  if (item.account.state === "failed") return "Usage could not be read.";
  const cause = causeText(item.usage?.cause ?? "");
  if (cause) return cause;
  return visibleWindows(item.usage?.windows ?? []).length || item.usage?.balances?.length ? undefined : "This provider reports no usage limits.";
}

const flows: readonly ConnectFlow[] = ["callback", "device", "code", "key"];

// The providers Add offers: plan sign-ins, then codes, then keys, of which the first ten show until a search or Show
// more, as the key list is long. more is how many keys wait behind Show more.
export function providerChoices(providers: readonly AccountProviderInfo[], query: string, expanded: boolean): { items: AccountProviderInfo[]; more: number } {
  const search = query.trim().toLowerCase();
  const matches = flows.flatMap(flow => providers.filter(p => p.connectFlow === flow && p.displayName.toLowerCase().includes(search)));
  const keys = matches.filter(p => p.connectFlow === "key").length;
  const hidden = !search && !expanded ? Math.max(0, keys - 10) : 0;
  return { items: matches.slice(0, matches.length - hidden), more: hidden };
}

// The rooms a Serves picker draws: those that match the search, in any case, the chosen first, at most cap of them,
// and how many more match.
export function roomChoices(rooms: readonly RoomSummary[], chosen: readonly string[], query: string, cap: number): { items: RoomSummary[]; more: number } {
  const search = query.trim().toLowerCase();
  const found = rooms.filter(room => room.name.toLowerCase().includes(search));
  const ordered = [...found.filter(room => chosen.includes(room.id)), ...found.filter(room => !chosen.includes(room.id))];
  return { items: ordered.slice(0, cap), more: Math.max(0, ordered.length - cap) };
}

// An account's item in the Accounts list page. Home links here, so an expired sign-in is a click from Sign in again.
export const accountPath = (id: string) => "/settings/accounts/" + encodeURIComponent(id);

export const reconnectUnavailable = (error: unknown) => error instanceof APIError && error.detail.code === "reconnect_unavailable";

// What Remove's confirm says it deletes.
export const removalPrompt = (method: ConnectMethod) => `Dyna deletes its ${method === "key" ? "key" : "sign-in"} where Dyna runs.`;

export const invalidInput = (error: unknown) => error instanceof APIError && error.detail.code === "invalid";

// Every Antigravity sign-in that ends without success says this and nothing of what agy printed: Dyna reads none of it, and an owner who sees a Google refusal must not retry.
export const loginUnfinished = "The login did not finish. If Google showed a verification or restriction message, stop and tell root; otherwise use Add again.";

// What a failed paste means. A paste the engine calls invalid stays correctable. Any other failure of the Antigravity flow (the process ended
// before the paste arrived, so the engine no longer has the sign-in) ends it with the fixed message and no Finish; other flows keep their retry.
export function pasteFailure(flow: ConnectFlow, error: unknown): { text: string; ended: boolean } {
  if (invalidInput(error)) return { text: "That is not the code for this sign-in. Paste the code the page shows, or the page's address.", ended: false };
  return flow === "code" ? { text: loginUnfinished, ended: true } : { text: "Could not finish sign-in. Try again.", ended: false };
}

// A status poll that failed to arrive: the Antigravity flow cannot be told to retry, as the sign-in may already have ended.
export const pollFailure = (flow: ConnectFlow) => flow === "code" ? loginUnfinished : "Could not reach the service. Try again.";

// What the Use section of an Antigravity account says and offers. While a switch is unfinished (it stays held, from the list, so a reload
// shows it too) the only thing offered is finishing it, on its target; nothing else, and no way back, because the engine accepts only the
// target until it is done.
export function agyUse(account: Account, held: AgySwitch | undefined, targetLabel: string | undefined): { note: string; button?: string; held: boolean } {
  if (held) {
    const target = targetLabel ?? "the other account";
    const note = `Switch to ${target} not finished${held.host ? `: host ${held.host}` : ""}. Antigravity sessions wait until it is.`;
    return account.id === held.target ? { note, button: `Finish switch to ${target}`, held: true } : { note, held: true };
  }
  if (account.active) return { note: "Every Antigravity session uses this account now.", held: false };
  return { note: "Every Antigravity session uses one account. Switching resumes Antigravity sessions waiting for quota right away, each with the messages it missed. It ends the work Antigravity left running, waits up to 5 minutes for running turns, and can take a few minutes.", button: "Use this account", held: false };
}

// What a finished switch says of the waiting sessions it resumed, by room; nothing when none waited.
export const resumedLine = (rooms: AgyResumedRoom[]) => rooms.length ? `Resumed ${rooms.reduce((n, room) => n + room.count, 0)} waiting neon sessions: ${rooms.map(room => `${room.room} ${room.count}`).join(", ")}` : "";

// An Antigravity switch or import that failed: the engine's own sentence, which never carries a sign-in.
export const switchProblem = (error: unknown) => error instanceof APIError ? error.detail.message : "Could not switch the account. Try again.";

export const refused = (error: unknown) => error instanceof APIError && error.detail.code === "conflict";

// The engine alone decides what a label may be, so the page only words its answer.
export const labelRefusal = (error: unknown) => error instanceof APIError && error.detail.code === "invalid" ? "Use 1 to 128 characters, without @." : "The label was not saved. Try again.";

// A session's Account row. A removed account has no label left to show.
export const accountChoiceName = (account: SessionAccountResponse) => !account.account ? "Automatic" : account.label || "Removed account";

const issueNotes: Record<SessionAccountIssue, string> = {
  removed: "Removed. Using Automatic.", signed_out: "Signed out. Using Automatic.",
  spent: "Limit reached. Using Automatic.", unavailable: "Unavailable right now. Using Automatic.",
};

export const accountChoiceNote = (issue?: SessionAccountIssue) => issue ? issueNotes[issue] : "";

// Model IDs as the owner types them, on lines or with commas.
export const parseModelIDs = (text: string) => [...new Set(text.split(/[\s,]+/).filter(Boolean))];

// Why a new provider was refused, in the owner's words.
export function addProviderError(error: unknown): string {
  if (error instanceof APIError && error.detail.code === "models_unavailable") return "This provider does not list its models. Enter the model IDs below.";
  if (error instanceof APIError && error.detail.code === "invalid") return "Check the name and address. The name cannot be one Dyna already has.";
  return "Could not save this provider. Try again.";
}

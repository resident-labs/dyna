import type { Account, ModelProvider, Profile, ProfileEntry, ThinkingLevel } from "./contract.gen.ts";
import { cliProvider } from "./accounts.ts";
import { APIError } from "./client.ts";
import type { Chip, Column } from "./settings-list.ts";

// A profile as the web lists and edits it: profile.list's stored profile with its read-only in-use count beside it
// flattened in, and the limits an editor may leave unset. profileForSave drops inUse again.
export type ProfileSummary = Omit<Profile, "allowedModels" | "compactTokens" | "maxConcurrent"> & { inUse: number; allowedModels?: string[] | null; compactTokens?: number; maxConcurrent?: number };

export const profileRows = (entries: readonly ProfileEntry[] | null): ProfileSummary[] => (entries ?? []).map(entry => ({ ...entry.profile, inUse: entry.inUse }));

// A person reads a profile, not its slugs, as in v1's profileLabels.ts: the slug's words as a name, with SHOWN_AS
// for those plain capitals get wrong.
const SHOWN_AS: Record<string, string> = { gpt: "GPT", glm: "GLM", mimo: "MiMo", deepseek: "DeepSeek" };
export const thinking: Record<ThinkingLevel, string> = {
  native: "model default", off: "no thinking", minimal: "minimal thinking", low: "low thinking", medium: "medium thinking", high: "high thinking", xhigh: "very high thinking", max: "maximum thinking",
};
export const providers: Record<ModelProvider, string> = { anthropic: "Anthropic", openai: "OpenAI-compatible", google: "Google (agy)", mistral: "Mistral Vibe" };

// Settings > Profiles (spec 5.13): its chips, its columns, its provider filter and what a row and the search read.
export const unrated = (profile: ProfileSummary) => !profile.taste && !profile.diagnostics && !profile.intelligence && !profile.cost;
export const profileChips: Chip<ProfileSummary>[] = [
  { id: "all", label: "All" }, { id: "inuse", label: "In use", test: profile => profile.inUse > 0 }, { id: "unrated", label: "Not rated", test: unrated },
];
// The values sort as numbers; an unset one is 0, so it sorts lowest.
const byNumber = (value: (profile: ProfileSummary) => number | undefined) => (a: ProfileSummary, b: ProfileSummary) => (value(a) ?? 0) - (value(b) ?? 0);
export const profileColumns: Column<ProfileSummary>[] = [
  { id: "name", label: "Name", width: "minmax(0, 1fr)", compare: (a, b) => a.name.localeCompare(b.name) },
  { id: "taste", label: "Taste", width: "44px", compare: byNumber(p => p.taste) },
  { id: "diagnostics", label: "Diag.", width: "44px", compare: byNumber(p => p.diagnostics) },
  { id: "intelligence", label: "Intel.", width: "44px", compare: byNumber(p => p.intelligence) },
  { id: "cost", label: "Thrift", width: "44px", compare: byNumber(p => p.cost) },
  { id: "maxConcurrent", label: "At once", width: "56px", compare: byNumber(p => p.maxConcurrent) },
  { id: "inUse", label: "In use", width: "50px", compare: byNumber(p => p.inUse) },
];
export const providerFilter = (provider: ModelProvider | "") => provider ? (profile: ProfileSummary) => profile.provider === provider : undefined;
export const profileText = (profile: ProfileSummary) => `${profile.name} ${profile.model} ${providers[profile.provider]}`;
// A row's second line. A wide row's columns leave the line little room, so it names the level alone ("no thinking"
// for off); a narrow row has no columns, so it says "thinking" and names what the columns would have shown.
export function profileLine(profile: ProfileSummary, compact: boolean): string {
  if (!compact) return `${profile.model} · ${profile.thinking === "off" ? thinking.off : thinking[profile.thinking].replace(/^model | thinking$/g, "")}`;
  return `${profile.model} · ${thinking[profile.thinking]}` + (unrated(profile) ? " · not rated" : "") + (profile.inUse ? ` · ${profile.inUse} in use` : "");
}

// A rating is one slider from 0, not rated, to 10: what a key makes it, or undefined for a key it leaves alone.
export function ratingKey(key: string, now: number): number | undefined {
  const next = ({ ArrowRight: now + 1, ArrowUp: now + 1, ArrowLeft: now - 1, ArrowDown: now - 1, PageUp: now + 3, PageDown: now - 3, Home: 1, End: 10, Backspace: 0, Delete: 0 } as Record<string, number>)[key];
  return next === undefined ? undefined : Math.max(0, Math.min(10, next));
}

// A typed concurrency limit: its digits, capped at 2^31 - 1, far past any real one, so a long paste still saves.
export const countField = (text: string) => Math.min(2 ** 31 - 1, Number(text.replace(/[^0-9]/g, "")));

// Blank or zero restores the default. Reject malformed counts rather than turning e.g. “1M” into one token.
export function tokenField(text: string): number | undefined {
  const digits = text.trim();
  if (!digits) return 0;
  if (!/^(?:\d+|\d{1,3}(?:,\d{3})+)$/.test(digits)) return undefined;
  const count = Number(digits.replaceAll(",", ""));
  return Number.isSafeInteger(count) ? count : undefined;
}

// Model IDs and proxy pins belong to one harness. Never carry them into or out of a CLI profile.
export function profileWithProvider(draft: ProfileSummary, provider: ModelProvider): ProfileSummary {
  const harness = provider === "mistral" ? "vibe" : provider === "google" ? "agy" : "pig";
  if (harness === (draft.harness ?? "pig")) return { ...draft, provider };
  return { ...draft, provider, harness, accountProvider: undefined, allowedModels: [], model: harness === "vibe" ? "mistral-large-4-0" : "",
    thinking: harness === "vibe" ? "native" : draft.thinking === "native" ? "medium" : draft.thinking };
}

// Preserve the profile’s other allowed models and hidden limits when the owner edits its model.
export function profileForSave(draft: ProfileSummary) {
  const { inUse: _inUse, ...profile } = draft;
  if ((profile.harness ?? "pig") !== "pig") delete profile.contextWindow;
  const model = profile.model.trim();
  return { ...profile, name: draft.name.trim(), model, allowedModels: Array.from(new Set([...(draft.allowedModels ?? []), model])),
    compactTokens: draft.compactTokens ?? 0, maxConcurrent: draft.maxConcurrent ?? 0 };
}

// Where a profile's sessions can go when it is removed, named as the session picker names them.
export function replacements(profiles: readonly ProfileSummary[], name: string): { name: string; label: string }[] {
  return profiles.filter(profile => profile.name !== name).map(profile => {
    const shown = profileLabel(profile);
    return { name: profile.name, label: `${shown.name} · ${shown.detail}` };
  });
}

export const sessionCount = (count: number) => `${count} ${count === 1 ? "session" : "sessions"}`;

export type ProfileModel = { id: string; provider: ModelProvider };

// Use the Messages API for Claude and Antigravity (including Gemini there). The rest use the OpenAI-compatible route.
export function profileModels(accounts: readonly Account[]): ProfileModel[] {
  const found = new Map<string, ProfileModel>();
  for (const account of accounts) {
    if (cliProvider(account.provider)) continue;
    const provider = account.provider === "anthropic" || account.provider === "antigravity" ? "anthropic" : "openai";
    for (const id of account.models ?? []) found.set(id, { id, provider });
  }
  return [...found.values()].sort((a, b) => a.id.localeCompare(b.id));
}

// "gpt-6.1-sol" is "GPT 6.1 Sol". Neighboring numbers are one version: "claude-opus-5-5" is "Claude Opus 5.5".
export function slugName(slug: string): string {
  const word = (part: string) => SHOWN_AS[part.toLowerCase()] ?? (/^v?\d/.test(part) ? part : part[0].toUpperCase() + part.slice(1).toLowerCase());
  const parts = (slug.split("/").pop() ?? "").split(/[-_\s]+/).filter(Boolean);
  return parts.map(word).join(" ").replace(/(?<=\d) (?=\d)/g, ".");
}

// One profile for the owner: its name, such as "Opus Rewrite", over "high thinking".
export function profileLabel(profile: ProfileSummary): { name: string; detail: string } {
  return { name: slugName(profile.name), detail: thinking[profile.thinking] };
}

// Why a profile change failed. The engine's refusal says what to do next (a host the profile cannot run on, a session that
// is closing), so it is shown as it is, with no "Try again" that would repeat the refusal. Only a failure that never
// reached the engine's decision (unreachable, renewing sign-in) is worth trying again.
const NOT_A_REFUSAL = ["unavailable", "renew", "renew-wait", "connect-unavailable", "connect-ended"];
export const profileChangeFailure = (error: unknown) => error instanceof APIError && error.detail.message && !NOT_A_REFUSAL.includes(error.detail.code) ? error.detail.message : "The profile did not change. Try again.";

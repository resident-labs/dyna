<script lang="ts">
  import { onMount } from "svelte";
  import { call } from "../client.ts";
  import { profileChangeFailure, profileLabel, profileRows, slugName, type ProfileSummary } from "../profiles.ts";
  import Icon from "./Icon.svelte";
  import MenuList from "./MenuList.svelte";
  // A session's profile, and the menu that changes it, with RoomMenu's keys. The row shows the store's profile, which
  // session.profile_changed updates, so the value moves only once the engine has changed it. Until the list loads, the
  // profile's name stands in for its label; opening the menu asks again after a failed load. With a room it is that room's advisor
  // instead: the same menu with None beside the profiles, which sets the room's advisor setting, and an empty profile reads None.
  // onchanged runs after a change and each time the menu opens, so a value another tab set is current before a choice.
  let { session, profile, switchable, room, onchanged }: { session: string; profile: string; switchable: boolean; room?: string; onchanged?: () => void } = $props();
  const NONE = "(none)";
  let profiles: ProfileSummary[] | undefined = $state();
  let open = $state(false), busy = $state(false), failure = $state("");
  let root: HTMLDivElement | undefined = $state();
  let button: HTMLButtonElement | undefined = $state();
  let current = $derived(profiles?.find(item => item.name === profile));
  let label = $derived(current ? profileLabel(current) : { name: profile ? slugName(profile) : "None", detail: "" });
  let rows = $derived([...(room ? [{ name: NONE, shown: { name: "None", detail: "" } }] : []), ...(profiles ?? []).map(item => ({ name: item.name, shown: profileLabel(item) }))]);
  async function load() {
    failure = "";
    await call("profile.list", {}).then(answer => { profiles = profileRows(answer.profiles); }, () => { failure = "The profiles did not load."; });
  }
  onMount(() => { void load(); });
  async function show(next: boolean, refocus = false) {
    if (busy) return;
    if (next && !profiles) await load();
    if (next) onchanged?.();
    open = next && Boolean(profiles);
    if (!open && refocus) button?.focus();
  }
  async function choose(name: string) {
    await show(false, true);
    if (name === (profile || NONE)) return;
    busy = true;
    failure = "";
    await (room ? call("room.set", { room, advisor: name === NONE ? "" : name }) : call("session.set_profile", { session, profile: name })).then(() => onchanged?.(), error => { failure = profileChangeFailure(error); });
    busy = false;
  }
</script>

<svelte:window onpointerdown={event => { if (open && event.target instanceof Node && !root?.contains(event.target)) void show(false); }} />
<div class="menu" bind:this={root}>
  {#if !switchable}<span class="names">{label.name}{#if label.detail}<small>{label.detail}</small>{/if}</span>{:else}
  <button type="button" class="open" bind:this={button} aria-disabled={busy} aria-haspopup="menu" aria-expanded={open} aria-label={`${room ? "Advisor" : "Profile"}: ${label.name} ${label.detail}. Change ${room ? "advisor" : "profile"}`}
    onclick={() => void show(!open)} onkeydown={event => { if (event.key === "ArrowDown") { event.preventDefault(); void show(true); } }}>
    <span class="names"><span class="name">{label.name}<Icon name="chevron" /></span>{#if label.detail}<small>{label.detail}</small>{/if}</span></button>{/if}
  {#if open && root && profiles}
    <MenuList label="Profiles" items={rows} keyOf={entry => entry.name} checked={profile || (room ? NONE : "")} anchor={root} onchoose={name => void choose(name)} onclose={refocus => void show(false, refocus)}>
      {#snippet row(entry)}<span class="names">{entry.shown.name}<small>{entry.shown.detail}</small></span>{/snippet}
    </MenuList>
  {/if}
</div>
{#if failure}<p role="alert">{failure}</p>{/if}

<style>
  .menu { position: relative; }
  .open { display: inline-flex; align-items: start; gap: 4px; max-width: 100%; margin: 0 -4px; padding: 0 4px; border: 0; border-radius: 4px; background: none; color: var(--text); font: inherit; text-align: left; cursor: pointer; }
  .open :global(svg) { flex: none; width: 14px; height: 14px; color: var(--muted); }
  .names { display: grid; grid-template-columns: minmax(0, 1fr); min-width: 0; }
  /* The chevron stays by the name, however long the line under it. */
  .name { display: flex; align-items: center; gap: 4px; }
  small { color: var(--muted); font-size: 12.5px; line-height: 18px; }
  .open:hover:not([aria-disabled="true"]), .open[aria-expanded="true"] { background: var(--hover); }
  .open[aria-disabled="true"] { opacity: 0.6; cursor: default; }
  .open:focus-visible { outline: 2px solid var(--focus); outline-offset: 2px; }
  p { margin: 4px 0 0; color: var(--danger); font-size: 12.5px; line-height: 1.3; }
</style>

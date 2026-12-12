<script lang="ts">
  import { onMount, tick, untrack } from "svelte";
  import { fileSize, formatTime } from "../feed.ts";
  import { sharedChild } from "../shared-tree.ts";
  import type { SharedEntry } from "../shared.ts";
  import Icon from "../ui/Icon.svelte";
  import VirtualList from "../ui/VirtualList.svelte";
  import type { Listing } from "./browser.ts";

  let { listing, failed, path, restore, onretry, onnavigate, onpreview, onclose }: {
    listing?: Listing; failed: boolean; path: string; restore?: string; onretry: () => void;
    onnavigate: (folder: string) => void; onpreview: (path: string) => void; onclose: () => void;
  } = $props();
  let dialog: HTMLDialogElement, close: HTMLButtonElement;
  let list: VirtualList<SharedEntry> | undefined = $state();
  let entries = $derived(listing?.entries ?? []);
  let crumbs = $derived(["Shared", ...(listing?.folder ?? path).split("/").filter(Boolean)]);
  let focusTarget = $state(untrack(() => restore));
  let outside = false;
  onMount(() => {
    dialog.showModal();
    return () => dialog.close();
  });
  $effect(() => {
    if (!listing || !restore) close.focus();
    const current = list;
    if (!current || !restore) return;
    const name = restore.split("/").at(-1);
    const index = entries.findIndex(entry => entry.name === name);
    if (index >= 0) void tick().then(() => current.reveal(index));
  });
  function walk(event: KeyboardEvent) {
    const target = event.target as HTMLElement;
    const index = Number(target.closest<HTMLElement>("[data-index]")?.dataset.index ?? -1);
    const last = entries.length - 1;
    const next = { ArrowDown: Math.min(last, index + 1), ArrowUp: index < 0 ? last : Math.max(0, index - 1), Home: 0, End: last }[event.key];
    if (listing && last >= 0 && next !== undefined) {
      event.preventDefault();
      focusTarget = sharedChild(listing.folder, entries[next].name);
      void list?.reveal(next);
    }
  }
</script>

<!-- The list and preview take turns in the top layer. The app's media backdrop and Escape handling apply to both. -->
<dialog class="media-viewer" bind:this={dialog} aria-label="Shared files" oncancel={onclose} onkeydown={walk}
  onpointerdown={event => { outside = event.target === dialog; }} onclick={event => { if (outside && event.target === dialog) onclose(); }}>
  <div class="panel">
    <header>
      <nav aria-label="Folder path">
        {#each crumbs as part, i}
          {#if i}<span>/</span>{/if}
          {#if i === crumbs.length - 1}<strong>{part}</strong>
          {:else}<button onclick={() => onnavigate(crumbs.slice(1, i + 1).join("/"))}>{part}</button>{/if}
        {/each}
      </nav>
      <button class="tool" aria-label="Close" title="Close" bind:this={close} onclick={onclose}><Icon name="close" /></button>
    </header>
    {#if failed}
      <div class="state" role="alert">Couldn’t open these files. <button onclick={onretry}>Try again</button></div>
    {:else if listing}
      {#if listing.filter}
        <div class="filter">
          <Icon name="search" /><code>{listing.filter}</code>
          {#if entries.length}
            <span>{entries.length} {entries.length === 1 ? "match" : "matches"}</span>
            <button class="clear" aria-label="Show all files" onclick={() => onnavigate(listing!.folder)}>Show all</button>
          {/if}
        </div>
      {/if}
      {#if entries.length}
        {#key listing}
          <VirtualList bind:this={list} items={entries} key={entry => entry.name} align="top" label="Files and folders" role="group" estimate={44}>
            {#snippet row(entry: SharedEntry)}
              {@const path = sharedChild(listing!.folder, entry.name)}
              <button class="entry" title={entry.name}
                {@attach node => { if (path === focusTarget) { node.focus({ preventScroll: true }); focusTarget = undefined; } }} onclick={() => entry.dir ? onnavigate(path) : onpreview(path)}>
                <Icon name={entry.dir ? "folder" : "file"} />
                <span class="name">{entry.name}</span>
                {#if entry.dir}<Icon name="forwardChevron" size={14} />
                {:else}<time datetime={entry.modified}>{formatTime(entry.modified)}</time><span class="size">{fileSize(entry.size)}</span>{/if}
              </button>
            {/snippet}
          </VirtualList>
        {/key}
      {:else}
        <div class="state" role="status">{#if listing.filter}No matching files. <button onclick={() => onnavigate(listing!.folder)}>Show all files</button>{:else}This folder is empty.{/if}</div>
      {/if}
    {:else}<div class="state" role="status">Loading…</div>{/if}
  </div>
</dialog>

<style>
  dialog[open] { position: fixed; inset: 0; display: grid; place-items: center; width: 100%; height: 100dvh; max-width: none; max-height: none; margin: 0; padding: 16px; border: 0; background: none; color: var(--text); }
  dialog::backdrop { background: var(--soft-scrim); }
  .panel { display: flex; flex-direction: column; width: min(100%, 640px); min-width: 0; max-height: min(80dvh, 640px); border: 1px solid var(--line); border-radius: 16px; background: var(--raised); box-shadow: 0 16px 48px var(--shadow-lg); overflow: hidden; }
  header, .filter { display: flex; align-items: center; flex: none; gap: 8px; min-height: 48px; padding: 4px 8px 4px 16px; border-bottom: 1px solid var(--line); color: var(--muted); }
  nav, code { max-height: 20dvh; overflow-y: auto; }
  nav { flex: 1; min-width: 0; display: flex; align-items: center; flex-wrap: wrap; gap: 0 8px; font-size: 14px; overflow-wrap: anywhere; }
  strong, .name { color: var(--text); }
  button { border: 0; padding: 0; background: none; color: inherit; font: inherit; cursor: pointer; }
  nav button { min-height: 32px; overflow-wrap: anywhere; }
  .clear { min-height: 32px; padding: 0 8px; color: var(--focus); }
  .clear:hover, nav button:hover, .state button { color: var(--text); text-decoration: underline; text-underline-offset: 3px; }
  button:focus-visible { outline: 2px solid var(--focus); outline-offset: -2px; }
  .tool { display: grid; place-items: center; flex: none; width: 32px; height: 32px; border-radius: 6px; }
  .tool:hover, .entry:hover { color: var(--text); background: var(--hover); }
  .filter { background: var(--sidebar); min-height: 40px; font-size: 12.5px; }
  code { flex: 1; min-width: 0; color: var(--text); font: 12.5px/1.5 var(--mono); overflow-wrap: anywhere; }
  .panel :global(.virtual) { height: auto; min-height: 0; }
  .entry { display: flex; align-items: center; width: 100%; min-height: 44px; gap: 10px; padding: 8px 16px; color: var(--muted); text-align: left; font-size: 13px; font-variant-numeric: tabular-nums; }
  .entry :global(svg), time { flex: none; }
  .name { flex: 1; min-width: 0; overflow-wrap: anywhere; font-size: 14px; }
  .size { flex: 0 0 70px; text-align: right; }
  .state { padding: 32px 16px; text-align: center; color: var(--muted); font-size: 14px; }
  @media (max-width: 640px) {
    dialog[open] { padding: 12px; }
    .panel { border-radius: 12px; }
    header, .filter { padding-right: 4px; }
    nav button, .clear { min-height: 44px; }
    .tool { width: 44px; height: 44px; }
    .entry { min-height: 52px; gap: 8px; }
    .name { font-size: 15px; }
    time { display: none; }
    .size { flex-basis: auto; }
  }
</style>

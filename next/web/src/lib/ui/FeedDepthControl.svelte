<script lang="ts">
  import type { FeedDepth } from "../feed-depth.ts";
  import Icon from "./Icon.svelte";
  import MenuList from "./MenuList.svelte";
  // Whose posts the room shows. On a phone the menu also holds the commentary switch, so the header keeps the room's name.
  let { value, onchange, commentary, oncommentary, tight, phone }: { value: FeedDepth; onchange: (value: FeedDepth) => void; commentary: boolean; oncommentary: (on: boolean) => void; tight: boolean; phone: boolean } = $props();
  const depths: { key: FeedDepth; label: string; about: string }[] = [
    { key: "root", label: "Council", about: "To or from you and the council" },
    { key: "leads", label: "Leads", about: "Also what the agents they started say to each other" },
    { key: "all", label: "All", about: "Every post in the room" },
  ];
  const comments = { key: "commentary" as const, label: "Include commentary", about: "What agents write while they work, and your direct messages" };
  let open = $state(false);
  // A phone's keyboard changes only the height, and it goes away as the menu opens.
  let width = window.innerWidth;
  let root: HTMLDivElement;
  let button: HTMLButtonElement | undefined = $state();
  function close(refocus: boolean) { open = false; if (refocus) button?.focus(); }
  function choose(key: string) {
    if (key === comments.key) oncommentary(!commentary);
    else { const depth = depths.find(item => item.key === key); if (depth) onchange(depth.key); }
    close(true);
  }
</script>

<svelte:window onresize={() => { if (window.innerWidth !== width) { width = window.innerWidth; close(false); } }} onpointerdown={event => { if (open && event.target instanceof Node && !root.contains(event.target)) close(false); }} />
<div class="show" bind:this={root}>
  <button type="button" class="quiet open" bind:this={button} aria-haspopup="menu" aria-expanded={open} aria-label="Show: {depths.find(item => item.key === value)?.label}{phone && commentary ? ", with commentary" : ""}" title="Whose posts show"
    onclick={() => { open = !open; }} onkeydown={event => { if (event.key === "ArrowDown") { event.preventDefault(); open = true; } }}>
    <span>{!phone && !tight ? "Show: " : ""}{depths.find(item => item.key === value)?.label}</span>{#if phone && commentary}<i></i>{/if}<Icon name="chevron" size={12} /></button>
  {#if open && button}<MenuList label="Whose posts show" items={phone ? [...depths, comments] : depths} keyOf={item => item.key} checked={value} toggles={{ [comments.key]: commentary }} anchor={button} side="start" onchoose={choose} onclose={close}>
    {#snippet row(item)}<span class="item">{item.label}<small>{item.about}</small></span>{/snippet}
  </MenuList>{/if}
</div>
{#if !phone}<button type="button" class="quiet commentary" aria-label={comments.label} aria-pressed={commentary} title="{comments.label}: {comments.about.toLowerCase()}, in grey." onclick={() => oncommentary(!commentary)}><Icon name="chat" size={16} />{#if !tight}<span>{comments.label}</span>{/if}</button>{/if}

<style>
  .show { position: relative; flex: none; }
  /* A quiet word, as the header's other controls are: no box until the pointer is on it. */
  .quiet { display: flex; flex: none; align-items: center; justify-content: center; gap: 6px; min-width: 30px; min-height: 30px; padding: 3px 8px; border: 0; border-radius: 6px; background: none; color: var(--muted); font: inherit; font-size: 13px; cursor: pointer; }
  .quiet:hover, .open[aria-expanded="true"] { background: var(--hover); color: var(--text); }
  .quiet:focus-visible { outline: 2px solid var(--focus); outline-offset: 0; }
  .commentary[aria-pressed="true"] { background: var(--selected); color: var(--text); }
  i { width: 6px; height: 6px; border-radius: 50%; background: var(--focus); }
  .item { display: grid; gap: 1px; }
  small { color: var(--muted); font-size: 12px; line-height: 16px; }
  @media (max-width: 640px), (hover: none) { .quiet { min-width: 40px; min-height: 40px; } }
</style>

<script lang="ts">
  import { tick } from "svelte";
  import type { Workflow2Run } from "../contract.gen.ts";
  import { graphPath, live, progress, runWords, span } from "./workflow.ts";
  import Icon from "../ui/Icon.svelte";

  // A conversation's workflow runs as chips in the strip under the composer, left of the terminal tabs. A chip is a link to the
  // run's graph: its state dot (running pulses, an idle inbox run is hollow, failed is red), name, progress and elapsed time. The
  // chips that fit show whole; the rest, and runs that ended over a day ago, wait behind "N more". On a phone they scroll sideways.
  let { room, runs, older, now, phone, onopen }: { room: string; runs: Workflow2Run[]; older: Workflow2Run[]; now: number; phone: boolean; onopen: (event: MouseEvent, run: string) => void } = $props();

  // Chips past the rail's right edge stay laid out (so the rail keeps its natural width and can grow back) but out of sight.
  let rail: HTMLElement | undefined = $state();
  let cut = $state(0);
  function measure() {
    if (!rail || phone) { cut = 0; return; }
    const edge = rail.getBoundingClientRect().right + 0.5, chips = Array.from(rail.children) as HTMLElement[];
    cut = chips.filter(chip => chip.getBoundingClientRect().right > edge).length;
  }
  $effect(() => { const el = rail; if (!el) return; const observer = new ResizeObserver(measure); observer.observe(el); return () => observer.disconnect(); });
  $effect(() => { void runs.map(run => run.run + progress(run) + span(run.started, run.ended, now)).join(); void phone; void tick().then(measure); });
  let hidden = $derived([...runs.slice(runs.length - cut), ...older]);

  let menu: HTMLElement | undefined = $state();
  let listing = $state(false);
  async function toggle() {
    listing = !listing;
    await tick();
    menu?.querySelector<HTMLElement>("[role=menuitem]")?.focus();
  }
  function walk(event: KeyboardEvent) {
    const entries = Array.from(menu?.querySelectorAll<HTMLElement>("[role=menuitem]") ?? []);
    const at = entries.findIndex(item => item === document.activeElement);
    const to = { ArrowDown: at + 1, ArrowUp: at - 1 }[event.key];
    if (to !== undefined) { event.preventDefault(); entries[(to + entries.length) % entries.length]?.focus(); }
    if (event.key === "Escape") { event.stopPropagation(); listing = false; menu?.parentElement?.querySelector<HTMLElement>("button")?.focus(); }
  }
  const label = (run: Workflow2Run) => [run.name, runWords[run.state].word, progress(run), span(run.started, run.ended, now)].filter(Boolean).join(", ");
</script>

<svelte:window onpointerdown={event => { if (!(event.target instanceof Element && event.target.closest(".runs-more"))) listing = false; }} />

{#snippet dot(run: Workflow2Run)}<span class="dot {run.state}" class:hollow={run.state === "idle"} aria-hidden="true"></span>{/snippet}

<nav class="runs" class:phone aria-label="Workflow runs" bind:this={rail}>
  {#each runs as run, index (run.run)}
    <a class="chip" class:off={index >= runs.length - cut} href={graphPath(room, run.run)} aria-label={label(run)} title={run.status || run.description || run.name}
      tabindex={index >= runs.length - cut ? -1 : undefined} onclick={event => onopen(event, run.run)}>
      {@render dot(run)}<span class="name">{run.name}</span>
      {#if progress(run)}<span class="figure">{progress(run)}</span>{/if}
      <span class="figure">{span(run.started, run.ended, now)}</span>
    </a>
  {/each}
</nav>
{#if hidden.length}
  <span class="runs-more">
    <button type="button" class="more" aria-haspopup="menu" aria-expanded={listing} onclick={toggle}>{hidden.length} more<Icon name="chevron" size={12} /></button>
    {#if listing}<div class="list" role="menu" tabindex="-1" bind:this={menu} onkeydown={walk}>
      {#each hidden as run (run.run)}<a role="menuitem" tabindex="-1" href={graphPath(room, run.run)} onclick={event => { listing = false; onopen(event, run.run); }}>
        {@render dot(run)}<span class="name">{run.name}</span><span class="figure">{live(run) ? progress(run) : runWords[run.state].word}</span><span class="figure">{span(run.started, run.ended, now)}</span></a>{/each}
    </div>{/if}
  </span>
{/if}

<style>
  .runs { position: relative; flex: 0 1 auto; display: flex; align-items: center; gap: 2px; min-width: 0; overflow: hidden; }
  /* A phone's chips scroll sideways; the right edge fades, so a cut-off chip reads as more to scroll to. */
  .runs.phone { overflow-x: auto; scrollbar-width: none; mask-image: linear-gradient(to right, var(--text) calc(100% - 48px), transparent); }
  /* A chip is a terminal tab's size: 26 px (32 on a phone), the 6 px radius, the selected wash on hover. */
  .chip { flex: none; display: flex; align-items: center; gap: 6px; height: 26px; max-width: 280px; padding: 0 8px; border-radius: 6px; color: var(--text);
    font-size: 12.5px; font-weight: 500; text-decoration: none; white-space: nowrap; }
  .phone .chip { height: 32px; }
  @media (hover: none) { .chip, .more { height: auto; min-height: 40px; } }
  .chip:hover { background: var(--selected); }
  .chip:focus-visible { outline: 2px solid var(--focus); outline-offset: -2px; }
  .chip.off { visibility: hidden; }
  .name { min-width: 0; overflow: hidden; text-overflow: ellipsis; }
  .figure { flex: none; color: var(--muted); font-weight: 400; font-variant-numeric: tabular-nums; }
  /* The state dot: 7 px, the working pulse while it runs (design-taste: only Working animates), hollow while an inbox waits. */
  .dot { flex: none; width: 7px; height: 7px; border-radius: 50%; background: var(--muted); opacity: 0.7; }
  .dot.running { background: var(--success); opacity: 1; animation: pulse 2s ease-in-out infinite; }
  .dot.hollow { background: none; box-shadow: inset 0 0 0 1.5px var(--muted); opacity: 1; }
  .dot.failed { background: var(--danger); opacity: 1; }
  @keyframes pulse { 50% { opacity: 0.35; } }
  .runs-more { position: relative; flex: none; }
  .more { display: flex; align-items: center; gap: 4px; width: auto; height: 26px; padding: 0 8px; color: var(--muted); font-size: 12.5px; font-weight: 500; white-space: nowrap; }
  .more:hover { color: var(--text); }
  .list { position: absolute; left: 0; bottom: calc(100% + 4px); z-index: 4; min-width: 260px; max-width: 360px; max-height: 50vh; overflow-y: auto; padding: 4px; display: grid;
    background: var(--raised); border: 1px solid var(--line); border-radius: 8px; box-shadow: 0 6px 20px var(--shadow-md); }
  .list a { display: flex; align-items: center; gap: 8px; padding: 6px 8px; border-radius: 6px; color: var(--text); font-size: 13.5px; text-decoration: none; white-space: nowrap; }
  .list a:hover, .list a:focus { background: var(--hover); outline: none; }
  .list .figure { font-size: 12.5px; }
  .list .name { flex: 1; }
</style>

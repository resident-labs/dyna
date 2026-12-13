<script lang="ts">
  import type { Workflow2Run } from "../contract.gen.ts";
  import { formatTime, fullTime } from "../feed.ts";
  import type { RoomStore } from "../room.svelte.ts";
  import Icon from "../ui/Icon.svelte";
  import Modal from "../ui/Modal.svelte";
  import { graphPath, progress, runWords, span, stripRuns } from "./workflow.ts";

  let { store, session, onopen }: { store: RoomStore; session?: string; onopen: (event: MouseEvent, run: string) => void } = $props();
  let runs = $derived(stripRuns(store.runs.values(), session));
  // Budget a readable name and figure for each link, reserving room for overflow. Never scroll the actions away.
  let width = $state(0);
  let roomy = $derived(width >= 400);
  let budget = $derived(roomy ? 194 : 168);
  let slots = $derived(Math.max(1, Math.floor((width - (runs.active.length * budget > width ? 48 : 0)) / budget)));
  let more = $derived(runs.active.length - slots);
  let now = $state(Date.now());
  let timing = $derived(runs.active.some(run => run.state === "running"));
  $effect(() => {
    if (!timing) return;
    now = Date.now();
    const timer = setInterval(() => now = Date.now(), 1000);
    return () => clearInterval(timer);
  });
  let panel = $state<"active" | "history">();
  let rows = $derived(panel === "history" ? runs.finished : runs.active);
  let read = $state<Promise<boolean>>();
  let historyButton: HTMLButtonElement | undefined = $state();
  let overflow: HTMLButtonElement | undefined = $state();
  const figure = (run: Workflow2Run) => progress(run) || (run.state === "idle" ? "Listening" : "Running");
  const owner = (run: Workflow2Run) => store.names.get(run.session) ?? run.session;
  function open(event: MouseEvent, id: string) {
    onopen(event, id);
    if (event.defaultPrevented) panel = undefined;
  }
</script>

<nav class="activity" aria-label="Active workflows" bind:clientWidth={width}>
  {#each runs.active.slice(0, slots) as run (run.run)}
    {@const elapsed = run.state === "running" && span(run.started, undefined, now)}
    <a class="run" class:quiet={run.state === "idle"} href={graphPath(store.room, run.run)} onclick={event => open(event, run.run)}
      aria-label={[run.name, runWords[run.state].word, progress(run), elapsed, !session && owner(run)].filter(Boolean).join(", ")}
      title={[run.name, !session && owner(run), run.status || run.description].filter(Boolean).join(" · ")}>
      <span class="dot" aria-hidden="true"></span><span class="name">{run.name}</span><span class="figure">{figure(run)}</span>
      {#if elapsed && roomy}<span class="figure">{elapsed}</span>{/if}
    </a>
  {:else}
    {#if store.runLoad === "failed"}
      <button type="button" class="quiet-line retry" onclick={() => void store.readRuns()}>Retry workflows</button>
    {:else}<span class="quiet-line">{store.runLoad === "loading" ? "Loading workflows…" : "No active workflows"}</span>{/if}
  {/each}
  {#if more > 0}
    <button type="button" class="work-action" aria-label={`${more} more active workflows`} title="All active workflows" aria-haspopup="dialog"
      bind:this={overflow} onclick={() => panel = "active"}>+{more}</button>
  {/if}
</nav>
<button type="button" class="work-action" aria-label="Workflow history" title="Workflow history" aria-haspopup="dialog" bind:this={historyButton}
  onclick={() => { panel = "history"; read = store.readRuns(session); }}><Icon name="history" /><span class="caption">History</span></button>

{#if panel}
  <Modal fit title={panel === "history" ? "Workflow history" : "Active workflows"} initial="a" opener={panel === "active" ? overflow : historyButton}
    onclose={() => { if (panel === "active" && !overflow) historyButton?.focus(); panel = undefined; }}>
    {#if panel === "history"}
      {#await read}<p role="status">Loading history…</p>
      {:then ok}
        {#if !ok}<p role="status">Couldn’t refresh history. <button type="button" class="retry" onclick={() => read = store.readRuns(session)}>Try again</button></p>
        {:else if !rows.length}<p>No finished workflows in recent runs.</p>{/if}
      {/await}
    {:else if !rows.length}<p>No active workflows.</p>{/if}
    <div class="entries">
      {#each rows as run (run.run)}
        {@const at = run.ended ?? run.started}
        <a class="entry" href={graphPath(store.room, run.run)} onclick={event => open(event, run.run)}>
          <span class="details"><strong>{run.name}</strong>
            <span>{[!session && owner(run), progress(run), run.state !== "idle" && span(run.started, run.ended, now)].filter(Boolean).join(" · ")}</span>
          </span>
          <span class="result"><span class={run.state}>{run.state === "idle" ? "Listening" : runWords[run.state].word}</span>
            <time datetime={at} title={fullTime(at)}>{formatTime(at)}</time></span>
          <Icon name="forwardChevron" size={14} />
        </a>
      {/each}
    </div>
  </Modal>
{/if}

<style>
  .activity { flex: 1; min-width: 0; display: flex; align-items: center; gap: 2px; container: activity / inline-size; }
  .run { display: flex; align-items: center; gap: 6px; padding: 0 8px; min-width: 0; max-width: 240px; height: 28px; border-radius: 6px;
    color: var(--text); font-size: 13px; font-weight: 500; white-space: nowrap; text-decoration: none; }
  @media (hover: hover) { .run:hover, .entry:hover { background: var(--selected); } }
  .entry:focus-visible { background: var(--selected); }
  .name, .quiet-line { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .figure, .quiet-line, .quiet { color: var(--muted); font-size: 12.5px; font-weight: 400; }
  .figure { flex: none; font-variant-numeric: tabular-nums; }
  .quiet-line { margin: 0 8px; }
  .dot { flex: none; width: 7px; height: 7px; border-radius: 50%; background: var(--success); }
  .quiet .dot { background: none; box-shadow: inset 0 0 0 1.5px var(--muted); }
  @media (prefers-reduced-motion: no-preference) { .run:not(.quiet) .dot { animation: pulse 2s ease-in-out infinite; } }
  @keyframes pulse { 50% { opacity: .4; } }
  @media (max-width: 640px), (hover: none) { .run { height: 44px; padding: 0 6px; } }
  @container activity (max-width: 190px) {
    .run { display: grid; grid-template-columns: 7px minmax(0, 1fr); gap: 0 5px; align-content: center; padding-right: 0; font-size: 12.5px; line-height: 16px; }
    .figure { grid-column: 2; overflow: hidden; text-overflow: ellipsis; }
  }
  .entries { margin: -6px -8px -8px; }
  .entry { display: flex; align-items: center; gap: 10px; padding: 7px 8px; border-radius: 8px; color: var(--muted); text-decoration: none; font-size: 13px; }
  .details { flex: 1; min-width: 0; }
  strong { display: block; color: var(--text); font-size: 14px; font-weight: 500; }
  .result { display: grid; text-align: right; font-variant-numeric: tabular-nums; }
  .failed { color: var(--danger); }
  .running { color: var(--success); }
  p { margin: 6px 0 12px; color: var(--muted); }
</style>

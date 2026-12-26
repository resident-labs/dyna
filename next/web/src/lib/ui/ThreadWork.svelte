<script lang="ts">
  import type { ComponentProps } from "svelte";
  import type { ToolFinished } from "../contract.gen.ts";
  import StatusPill from "./StatusPill.svelte";
  import { failedSteps, withFinished, workFoldLabel } from "../timeline.ts";
  import Icon from "./Icon.svelte";
  import TranscriptWorkRow from "./TranscriptWorkRow.svelte";

  // Keep narration in place. Completed work shrinks to a count and duration between messages;
  // a live group shows each step without a click.
  let { fold, items: reported, finished, ...row }: Omit<ComponentProps<typeof TranscriptWorkRow>, "failedCount"> & {
    fold: boolean; finished?: ReadonlyMap<string, ToolFinished>;
  } = $props();
  let items = $derived(withFinished(reported, finished));
  let failedCount = $derived(failedSteps(items));
  // Keep an explicitly opened row mounted when narration adds a fold header.
  let open = $state(false);
</script>

<div class="work-fold">
  {#if fold}
    <button class="work-header" aria-expanded={open} onclick={() => { open = !open; if (open) row.onopen(); }}>
      {workFoldLabel(items)}
      {#if !open && failedCount}
        · <StatusPill tone="failed" label={failedCount === 1 ? "1 failed step" : `${failedCount} failed steps`} word />
      {/if}
      <span class:open><Icon name="chevron" size={14} /></span>
    </button>
  {/if}
  {#if !fold || open}<TranscriptWorkRow {...row} {items} {failedCount} onopen={() => { open = true; row.onopen(); }} />{/if}
</div>

<style>
  .work-fold { display: flex; flex-direction: column; gap: 6px; min-width: 0; }
  .work-header { display: flex; align-items: center; align-self: flex-start; text-align: left; gap: 4px; min-height: 24px; padding: 0; border: 0; background: none; color: var(--muted); font: inherit; font-size: 14px; cursor: pointer; }
  .work-header:hover { color: var(--text); }
  .work-header:focus-visible { outline: 2px solid var(--focus); }
  .work-header span { display: inline-flex; transform: rotate(-90deg); }
  .work-header span.open { transform: none; }
  @media (pointer: coarse) { .work-header { min-height: 40px; } }
</style>

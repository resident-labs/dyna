<script lang="ts">
  import type { ComponentProps } from "svelte";
  import { workFoldLabel } from "../timeline.ts";
  import Icon from "./Icon.svelte";
  import TranscriptWorkRow from "./TranscriptWorkRow.svelte";

  // Keep narration in place. Completed work shrinks to a count and duration between messages;
  // a live group shows each step without a click.
  let { fold, ...row }: ComponentProps<typeof TranscriptWorkRow> & { fold: boolean } = $props();
  let open = $state(false);
</script>

{#if fold}
  <div class="work-fold">
    <button class="work-header" aria-expanded={open} onclick={() => { open = !open; if (open) row.onopen(); }}>{workFoldLabel(row.items)}<span class:open><Icon name="chevron" size={14} /></span></button>
    {#if open}<TranscriptWorkRow {...row} />{/if}
  </div>
{:else}
  <TranscriptWorkRow {...row} />
{/if}

<style>
  .work-fold { display: flex; flex-direction: column; gap: 6px; min-width: 0; }
  .work-header { display: flex; align-items: center; align-self: flex-start; gap: 4px; min-height: 24px; padding: 0; border: 0; background: none; color: var(--muted); font: inherit; font-size: 14px; cursor: pointer; }
  .work-header:hover { color: var(--text); }
  .work-header:focus-visible { outline: 2px solid var(--focus); }
  .work-header span { display: inline-flex; transform: rotate(-90deg); }
  .work-header span.open { transform: none; }
  @media (pointer: coarse) { .work-header { min-height: 40px; } }
</style>

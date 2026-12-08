<script lang="ts">
  // A state that needs the owner, drawn as T3 Code draws thread status: a small dot and a short label in the tone's
  // color, with no fill or border. In a dense row, dot shows a larger dot alone; its label moves to the tooltip.
  // word shows the label alone, for a status word inside a muted line whose dot shows elsewhere.
  // A count is the number alone in the tone's color, with no circle (spec 5.13); its parent names it.
  // Working's dot has a still, soft halo, as in the chosen room mockup (note 6); nothing moves.
  let { tone, label, title = label, dot = false, triangle = false, word = false, count }: {
    tone: "warning" | "error" | "blocked" | "failed" | "working" | "background"; label: string; title?: string; dot?: boolean; triangle?: boolean; word?: boolean; count?: number;
  } = $props();
  let error = $derived(tone === "error" || tone === "blocked" || tone === "failed");
</script>
{#if count !== undefined}<span class="count" class:error aria-hidden="true">{count > 99 ? "99+" : count}</span>
{:else}<span class="status" class:dot class:word class:error class:working={tone === "working"} class:background={tone === "background"} {title} role={dot ? "img" : undefined}
  aria-label={dot ? title : undefined}>{#if triangle}<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><path d="M12 3 2 20h20zM12 10v4M12 17h.01" /></svg>{:else if !word}<i></i>{/if}{#if !dot}{#if word}{label}{:else}<span class="text">{label}</span>{/if}{/if}</span>{/if}
<style>
  .status { display: inline-flex; align-items: center; gap: 5px; flex: none; color: var(--attention); opacity: 0.9;
    font-size: 12.5px; font-weight: 500; line-height: 1.25; white-space: nowrap; }
  .text { min-width: 0; overflow: hidden; text-overflow: ellipsis; }
  /* A word sits in its muted line's text, so the line's ellipsis can cut it. */
  .word { display: inline; }
  .error { color: var(--danger); }
  .working { color: var(--success); }
  .background { color: var(--muted); }
  .background i { background: currentColor; }
  .count { flex: none; color: var(--attention); font-size: 13px; font-weight: 600; font-variant-numeric: tabular-nums; }
  .count.error { color: var(--danger); }
  i, svg { flex: none; }
  i { width: 6px; height: 6px; border-radius: 50%; background: var(--attention-fill); }
  .error i, .working i { background: currentColor; }
  .dot { width: 14px; height: 14px; justify-content: center; }
  .dot i { width: 9px; height: 9px; }
  .working i { box-shadow: 0 0 0 3px color-mix(in oklab, currentColor 22%, transparent); }
</style>

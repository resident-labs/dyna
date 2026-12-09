<script lang="ts">
  import type { DiffHunk } from "../instruction-diff.ts";
  // A text change as red and green lines, one hunk after another under its line number. With onjump the number is a
  // button that goes to the line, as in the Instructions editor; otherwise it only labels the hunk.
  let { hunks, onjump }: { hunks: DiffHunk[]; onjump?: (line: number) => void } = $props();
</script>

{#each hunks as hunk, index (index)}
  {#if onjump}<button class="line-number" type="button" onclick={() => onjump(hunk.line)}>Line {hunk.line}</button>
  {:else}<div class="line-number">Line {hunk.line}</div>{/if}
  {#each hunk.lines as line, at (at)}
    <div class:add={line.kind === "add"} class:remove={line.kind === "remove"} class:same={line.kind === "same"} class="diff"><span>{line.kind === "add" ? "+" : line.kind === "remove" ? "−" : ""}</span>{line.text}</div>
  {/each}
{/each}

<style>
  .line-number { display: block; width: 100%; box-sizing: border-box; border: 0; border-radius: 0; background: var(--hover); color: var(--muted); font: inherit; text-align: left; font-size: 11px; padding: 3px 10px; }
  button.line-number { cursor: pointer; }
  button.line-number:hover { background: var(--selected); }
  .diff { display: flex; gap: 8px; padding: 4px 10px; white-space: pre-wrap; overflow-wrap: anywhere; }
  .diff span { flex: none; width: 8px; }
  .diff.same { color: var(--muted); }
  .diff.add { background: color-mix(in srgb, var(--success) 12%, transparent); }
  .diff.remove { background: color-mix(in srgb, var(--danger) 12%, transparent); }
  @media (max-width: 700px) { button.line-number { min-height: 40px; } }
</style>

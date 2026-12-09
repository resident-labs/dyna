<script lang="ts">
  import type { Snippet } from "svelte";
  import DiffHunks from "./DiffHunks.svelte";
  import Icon from "./Icon.svelte";
  import { unifiedHunks } from "../instruction-diff.ts";
  import { sectionChange, sectionName } from "../notices.ts";
  import type { PromptSectionChange } from "../contract.gen.ts";
  // A prompt update as one quiet line, "Prompt update · AGENTS.md +3 −1 · Profiles +1 −1", that opens to each section's
  // change as the model read it. A section shows its owner name and its raw key on hover. children come first when open,
  // such as the sessions a folded update reached.
  let { sections, lead, open, ontoggle, children }: {
    sections: PromptSectionChange[]; lead: string; open: boolean; ontoggle: () => void; children?: Snippet;
  } = $props();
  // A diff cut short holds fewer changed lines than the section counts.
  const cut = ({ diff, added, removed }: PromptSectionChange) =>
    (diff ?? "").split("\n").filter(line => line.startsWith("+") || line.startsWith("-")).length < added + removed;
</script>

<button type="button" class="line" aria-expanded={open} onclick={ontoggle}>
  <span>{lead}{#each sections as section (section.name)}{" · "}<span class="name" title={section.name}>{sectionName(section.name)}</span>{" "}{sectionChange(section)}{/each}</span>
  <span class="chevron" class:open><Icon name="chevron" size={14} /></span>
</button>
{#if open}<div class="sections">
  {@render children?.()}
  {#each sections as section (section.name)}
    <section>
      <h4 title={section.name}>{sectionName(section.name)} <span>{section.change === "added" ? "new" : sectionChange(section)}</span></h4>
      {#if section.change === "removed"}<p>The session no longer reads this section.</p>
      {:else}<div class="hunks"><DiffHunks hunks={unifiedHunks(section.diff ?? "")} /></div>
        {#if cut(section)}<p>Diff cut at 8 KB; the counts above are for the whole change.</p>{/if}{/if}
    </section>
  {/each}
</div>{/if}

<style>
  .line { all: unset; display: inline-flex; align-items: flex-start; gap: 8px; max-width: 100%; cursor: pointer; border-radius: 6px; overflow-wrap: anywhere; }
  .line:hover { color: var(--text); }
  .line:focus-visible { outline: 2px solid var(--focus); outline-offset: 2px; }
  .name { text-decoration: underline dotted; text-decoration-color: color-mix(in srgb, currentColor 40%, transparent); text-underline-offset: 3px; }
  .chevron { display: inline-flex; flex: none; padding-top: 2px; transform: rotate(-90deg); }
  .chevron.open { transform: none; }
  .sections { display: flex; flex-direction: column; gap: 12px; margin: 8px 0 4px; }
  .sections :global(p) { margin: 0; color: var(--muted); }
  section { display: flex; flex-direction: column; gap: 6px; }
  h4 { margin: 0; color: var(--text); font-size: 12.5px; font-weight: 600; }
  h4 span { margin-left: 4px; color: var(--muted); font-weight: 400; font-variant-numeric: tabular-nums; }
  .hunks { max-height: 360px; overflow: auto; border: 1px solid var(--line); border-radius: 6px; color: var(--text); font-size: 12.5px; }
</style>

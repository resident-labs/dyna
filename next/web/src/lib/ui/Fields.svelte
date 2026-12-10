<script lang="ts">
  import type { Field } from "../fields.ts";
  import CollapsibleBody from "./CollapsibleBody.svelte";
  import Fields from "./Fields.svelte";

  // JSON a tool call took or gave, as fields: a row per fact, with a group's rows under a hairline.
  let { fields }: { fields: Field[] } = $props();
  const long = 300;
</script>

{#snippet value(field: Field)}
  {#if field.kind === "commit"}<code>{field.commit.slice(0, 7)}</code>
  {:else if field.kind === "branch"}<code>{field.branch}</code>
  {:else if field.kind === "link"}<a class="link" href={field.href} target="_blank" rel="noopener noreferrer">{field.href}</a>
  {:else if field.kind === "list" && field.inline}{#each field.items as item, index (index)}{#if index}{", "}{/if}{@render value(item)}{/each}
  {:else if field.kind === "list"}<ul>{#each field.items as item, index (index)}<li>{@render value(item)}</li>{/each}</ul>
  {:else if field.kind === "text" && field.text.length > long}<CollapsibleBody><span class="text">{field.text}</span></CollapsibleBody>
  {:else if field.kind === "text"}<span class="text">{field.text}</span>{/if}
{/snippet}

<dl>
  {#each fields as field, index (index)}
    {#if field.kind === "group"}
      <dt class="head">{field.label}</dt><dd class="group"><Fields fields={field.fields} /></dd>
    {:else if field.label}<dt>{field.label}</dt><dd>{@render value(field)}</dd>
    {:else}<dd class="whole">{@render value(field)}</dd>{/if}
  {/each}
</dl>

<style>
  dl { display: grid; grid-template-columns: fit-content(40%) minmax(0, 1fr); gap: 4px 12px; margin: 0; container: fields / inline-size; font-size: 13px; line-height: 1.45; }
  dt { min-width: 0; color: var(--muted); overflow-wrap: anywhere; }
  dd { min-width: 0; margin: 0; overflow-wrap: anywhere; }
  .head { grid-column: 1 / -1; margin-top: 4px; color: var(--text); font-weight: 600; }
  .group { grid-column: 1 / -1; padding-left: 12px; border-left: 1px solid var(--line); }
  .whole { grid-column: 1 / -1; }
  .text { white-space: pre-line; }
  ul { margin: 0; padding: 0; list-style: none; }
  code { font-family: var(--mono); font-size: 12.5px; overflow-wrap: anywhere; }
  .link { color: var(--focus); text-decoration: none; }
  .link:hover { text-decoration: underline; }
  .link:focus-visible { outline: 2px solid var(--focus); outline-offset: 2px; border-radius: 2px; }
</style>

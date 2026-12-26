<script lang="ts">
  import type { FeedDepth } from "../feed-depth.ts";
  import Icon from "./Icon.svelte";
  let { value, onchange, commentary, oncommentary, tight }: { value: FeedDepth; onchange: (value: FeedDepth) => void; commentary: boolean; oncommentary: (on: boolean) => void; tight: boolean } = $props();
</script>

<label class="feed-depth" title="Council: what you and the council write or get. Leads: also what the agents they started say to each other. All: every post. Activity stays visible.">
  <span>Show:</span>
  <select aria-label="Feed visibility" {value} onchange={event => onchange(event.currentTarget.value as FeedDepth)}>
    <option value="root">Council</option>
    <option value="leads">Leads</option>
    <option value="all">All</option>
  </select>
</label>
<button type="button" class="commentary" aria-label="Include commentary" aria-pressed={commentary} title="Include commentary: also show what agents write while they work, and your direct messages with them, in grey." onclick={() => oncommentary(!commentary)}><Icon name="chat" size={16} />{#if !tight}<span>Include commentary</span>{/if}</button>

<style>
  .feed-depth { display: flex; align-items: center; gap: 0; flex-shrink: 0; color: var(--muted); font-size: 12px; }
  /* A quiet word with a chevron, as the header's other controls are: no box until the pointer is on it. */
  select { appearance: none; field-sizing: content; width: auto; min-height: 30px; padding: 3px 22px 3px 8px; border: 0; border-radius: 6px; color: var(--text); font: inherit; cursor: pointer;
    background: no-repeat right 6px center / 10px url("data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 24 24' fill='none' stroke='%239c9fa6' stroke-width='3' stroke-linecap='round' stroke-linejoin='round'%3E%3Cpath d='m6 9 6 6 6-6'/%3E%3C/svg%3E"); }
  select:hover { background-color: var(--hover); }
  select:focus-visible { outline: 2px solid var(--focus); outline-offset: 0; }
  .commentary { display: flex; flex: none; align-items: center; justify-content: center; gap: 6px; min-width: 30px; min-height: 30px; padding: 3px 8px; border: 0; border-radius: 6px; background: none; color: var(--muted); font: inherit; font-size: 12px; cursor: pointer; }
  .commentary:hover { background: var(--hover); }
  .commentary[aria-pressed="true"] { background: var(--selected); color: var(--text); }
  .commentary:focus-visible { outline: 2px solid var(--focus); outline-offset: 0; }
  option { background: var(--raised); color: var(--text); }
  @media (max-width: 640px) {
    .feed-depth > span { display: none; }
    select { min-height: 44px; color: var(--muted); }
    .commentary { padding: 0; }
  }
  @media (max-width: 640px), (hover: none) { .commentary { min-width: 40px; min-height: 40px; } }
  /* On the narrowest phones the room's name needs the space around the controls. */
  @media (max-width: 360px) {
    select { padding: 3px 14px 3px 0; background-position: right 0 center; }
    .commentary { margin-inline: -6px; }
  }
</style>

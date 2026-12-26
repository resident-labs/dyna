<script lang="ts">
  import { APIError, call } from "../client.ts";
  import { mentionOf, nameProblem } from "../name-problem.ts";
  import SessionFace from "./SessionFace.svelte";
  // A session's row while the owner renames it. Enter, Tab or a press elsewhere saves, Escape keeps the old name. A name that
  // can't be used stays in the field with the reason under it, and the row itself follows the engine's event.
  let { session, name, root, others, rows, onclose }: {
    session: string; name: string; root: boolean; others: string[]; rows: unknown; onclose: (refocus: boolean) => void;
  } = $props();
  // svelte-ignore state_referenced_locally
  const previous = name;
  let value = $state(previous), busy = $state(false), refused = $state(""), over = false;
  let next = $derived(value.trim().replace(/\s+/g, " "));
  // Two open names must differ as mentions, in any case.
  const same = (other: string) => mentionOf(other).toLowerCase() === mentionOf(next).toLowerCase();
  let problem = $derived(next && next !== previous ? nameProblem(mentionOf(next), others.some(same) ? [mentionOf(next)] : []) : undefined);
  let shown = $derived(refused || problem);
  function close(refocus: boolean) {
    if (over) return;
    over = true;
    onclose(refocus);
  }
  async function save(refocus: boolean) {
    if (busy || over) return;
    if (!next || next === previous) { close(refocus); return; }
    if (problem) return;
    busy = true;
    await call("session.rename", { session, name: next }).then(() => close(refocus), (error: unknown) => {
      refused = error instanceof APIError && error.detail.code === "conflict" ? "This name is already in use." : "The name was not saved. Try again.";
    });
    busy = false;
  }
  function keys(event: KeyboardEvent) {
    if (event.isComposing) return;
    if (event.key !== "Enter" && event.key !== "Escape") return;
    event.preventDefault();
    event.stopPropagation();
    if (event.key === "Escape") close(true); else void save(true);
  }
  // A status change can move the row while the owner types, and the browser then takes focus from the field. That is not
  // leaving it: focus comes back, and nothing is saved. rows changes whenever the list does.
  let field: HTMLInputElement | undefined, form: HTMLDivElement, moved = -Infinity;
  $effect.pre(() => { void rows; moved = performance.now(); });
  function blurred(event: FocusEvent) {
    if (event.relatedTarget) { void save(false); return; }
    requestAnimationFrame(() => {
      if (!over && field?.isConnected && document.activeElement === document.body && performance.now() - moved < 200) field.focus();
    });
  }
  function start(input: HTMLInputElement) { field = input; input.focus(); input.select(); }
</script>

<svelte:window onpointerdown={event => { if (event.target instanceof Node && !form.contains(event.target)) void save(false); }} />
<div class="rename" bind:this={form}>
  <SessionFace name={previous} {root} dot="idle" />
  <div class="field">
    <input {@attach start} bind:value={value} oninput={() => { refused = ""; }} onkeydown={keys} onblur={blurred} readonly={busy} aria-label="New name for {previous}"
      aria-invalid={!!shown} aria-describedby={shown ? "rename-problem" : undefined} autocomplete="off" autocapitalize="words" spellcheck="false" enterkeyhint="done" maxlength="64" />
    {#if shown}<p id="rename-problem" role="alert">{shown}</p>{/if}
  </div>
</div>

<style>
  .rename { flex: 1; min-width: 0; min-height: 48px; box-sizing: border-box; display: flex; align-items: center; gap: 8px; padding: 4px 16px 4px 0; }
  .field { flex: 1; min-width: 0; }
  input { box-sizing: border-box; width: 100%; height: 30px; padding: 0 8px; border: 1px solid var(--line); border-radius: 6px; background: var(--bg); color: var(--text); font: inherit; font-size: 14px; font-weight: 600; }
  input:focus-visible { border-color: var(--focus); outline: none; box-shadow: 0 0 0 1px var(--focus); }
  input[aria-invalid="true"] { border-color: var(--danger); box-shadow: none; }
  p { margin: 4px 0 0; color: var(--danger); font-size: 12.5px; line-height: 1.3; }
  /* A phone zooms into a field with smaller text. */
  @media (max-width: 640px), (hover: none) { input { height: 40px; font-size: 16px; } }
</style>

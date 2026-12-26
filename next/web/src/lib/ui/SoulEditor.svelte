<script lang="ts">
  import { call } from "../client.ts";
  import { soulProblem } from "../soul.ts";
  import Modal from "./Modal.svelte";
  // Edits one agent's SOUL.md, from its About panel or the room's settings.
  let { session, name, soul, onclose, onsaved }: { session: string; name: string; soul: string; onclose: () => void; onsaved?: () => void } = $props();
  // svelte-ignore state_referenced_locally (the editor opens on the text as it is, and a change from elsewhere does not overwrite a draft)
  let text = $state(soul);
  let busy = $state(false), failure = $state("");
  let problem = $derived(soulProblem(text));
  async function save() {
    if (busy || problem) return;
    busy = true; failure = "";
    try {
      await call("session.soul", { session, soul: text });
    } catch (reason) {
      failure = reason instanceof Error ? reason.message : "That did not save. Try again.";
      busy = false;
      return;
    }
    busy = false;
    onsaved?.();
    onclose();
  }
</script>

<Modal title={`SOUL.md of ${name}`} {onclose} {busy} initial="textarea">
  <label>Who {name} is, how it acts and what its job is
    <textarea bind:value={text} rows="10" disabled={busy}></textarea>
  </label>
  <p class="muted">At most 200 words. {name} reads it from its next turn. Leave it empty for the default.</p>
  {#if problem || failure}<p class="problem" role="alert">{problem ?? failure}</p>{/if}
  {#snippet actions()}
    <button type="button" class="btn" disabled={busy} onclick={onclose}>Cancel</button>
    <button type="button" class="btn fill" disabled={busy || !!problem} onclick={() => void save()}>{busy ? "Saving…" : "Save"}</button>
  {/snippet}
</Modal>

<style>
  label { display: grid; gap: 6px; font-size: 13px; font-weight: 600; }
  textarea { box-sizing: border-box; width: 100%; padding: 9px 10px; border: 1px solid var(--line); border-radius: 6px; background: transparent; color: var(--text); font: inherit; font-size: 14px; font-weight: 400; line-height: 1.45; resize: vertical; }
  textarea:focus-visible { outline: 2px solid var(--focus); outline-offset: 2px; }
  p { margin: 8px 0 0; font-size: 13px; }
  .muted { color: var(--muted); }
  .problem { color: var(--danger); font-weight: 500; }
</style>

<script lang="ts">
  import { call } from "../client.ts";
  import { activationWarning, type ProviderSwitch } from "../accounts.ts";
  import type { AccountsActivateResponse, RoomSummary } from "../contract.gen.ts";
  import Modal from "./Modal.svelte";

  // The choices and impact are a snapshot, not a live form. A later list refresh must never silently change the
  // account being confirmed. Selecting a different account discards the previous preview, even if it arrives late.
  let { review, rooms, onclose, onerror, onconfirm }: {
    review: ProviderSwitch; rooms: RoomSummary[]; onclose: () => void; onerror: (reason: unknown) => void;
    onconfirm: (account: string, preview: AccountsActivateResponse) => Promise<void>;
  } = $props();
  let selected = $state("");
  let account = $derived(selected || review.initial?.id || "");
  let retry = $derived(review.row.state === "held" && account === (review.row.target || review.row.account));
  let preview: AccountsActivateResponse | undefined = $state.raw(), checking = $state(false);
  let sessions = $derived(preview?.sessions ?? []);
  let waiting = $derived(sessions.filter(session => activationWarning(session)));
  $effect(() => {
    const id = account;
    if (!id) return;
    let live = true;
    preview = undefined;
    void call("accounts.activate", { account: id }).then(result => {
      if (!live) return;
      if (result.provider !== review.row.provider) onerror(new Error("Provider changed"));
      else preview = result;
    }, reason => { if (live) onerror(reason); });
    return () => { live = false; };
  });
  function submit() {
    if (checking || !preview) return;
    checking = true;
    void onconfirm(account, preview);
  }
</script>

<Modal title={review.row.state === "held" ? `Recover ${review.name}` : `Switch ${review.name} account`} {onclose} fit busy={checking} initial="[data-cancel]">
  <div class="preview">
    {#if review.row.state === "held"}<p>{review.name} is on hold. Its sessions are waiting. {review.row.detail ?? ""}</p>
    {:else}<p>{review.name} now uses <strong>{review.current}</strong>. Dyna pauses new work for up to five minutes while running work finishes, then stops any remaining requests.</p>{/if}
    <label>Account for all rooms
      <select value={account} disabled={checking} onchange={event => { preview = undefined; selected = event.currentTarget.value; }}>
        {#each review.choices as choice}<option value={choice.id}>{choice.name}</option>{/each}
      </select>
    </label>
    {#if preview}
      <div role="status">
        <strong>{sessions.length} {sessions.length === 1 ? "session" : "sessions"} affected</strong>
        {#if waiting.length}<p class="warning">{waiting.length} {waiting.length === 1 ? "session will" : "sessions will"} still have work waiting.</p>{/if}
        {#if preview.ambiguous?.length}<p class="warning">These models need a provider choice: {preview.ambiguous.join(", ")}.</p>{/if}
      </div>
      {#if waiting.length}<ul>{#each waiting as session}<li><strong>{rooms.find(room => room.id === session.room)?.name ?? session.room} / {session.name}</strong> · {activationWarning(session)}</li>{/each}</ul>{/if}
      <p class="note">Dyna restarts {review.name} with the selected account. If it fails, {review.name} stays on hold. Other providers keep running.</p>
    {:else}<p role="status">Checking which sessions this affects…</p>{/if}
  </div>
  {#snippet actions()}
    <button type="button" class="btn" data-cancel disabled={checking} onclick={onclose}>Cancel</button>
    <button type="button" class="btn fill" disabled={!preview || checking} onclick={submit}>{checking ? "Checking…" : retry ? "Retry this account" : "Switch account"}</button>
  {/snippet}
</Modal>

<style>
  .preview { display: grid; gap: 16px; grid-template-columns: minmax(0, 1fr); }
  p, ul { margin: 0; }
  label { display: grid; gap: 6px; font-weight: 600; }
  select { width: 100%; min-width: 0; min-height: 36px; padding: 0 8px; border: 1px solid var(--firm); border-radius: 6px; background: var(--bg); color: var(--text); font: inherit; font-weight: 400; }
  select:focus-visible { outline: 2px solid var(--focus); }
  ul { padding-left: 18px; }
  li + li { margin-top: 6px; }
  .warning { color: var(--attention); }
  .note { color: var(--muted); font-size: 13px; }
  @media (hover: none) { select { min-height: 44px; } }
</style>

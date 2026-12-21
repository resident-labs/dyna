<script lang="ts">
  import { onMount } from "svelte";
  import type { Attachment } from "../contract.gen.ts";
  import Modal from "./Modal.svelte";
  import Icon from "./Icon.svelte";

  let { file, html, onclose }: { file?: Attachment; html?: string; onclose: () => void } = $props();

  let hours = $state(24), busy = $state(true), copied = $state(false);
  let error = $state(""), notice = $state("");
  let link = $state<{ url: string; path: string; expires: number }>();
  let endpoint = "";

  onMount(() => { void request("GET"); });

  $effect(() => {
    if (!link) return;
    const timer = setTimeout(() => { link = undefined; notice = "Link expired."; }, link.expires - Date.now());
    return () => clearTimeout(timer);
  });

  function copy() {
    const fallback = () => notice = "Select the link above to copy it manually.";
    if (!navigator.clipboard) return fallback();
    void navigator.clipboard.writeText(link!.url).then(() => copied = true, fallback);
  }

  async function request(method: "GET" | "PUT" | "DELETE") {
    busy = true;
    copied = false;
    notice = error = "";
    try {
      if (!endpoint) {
        let digest = file?.sha256;
        if (!digest) {
          const bytes = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(html));
          digest = Array.from(new Uint8Array(bytes), byte => byte.toString(16).padStart(2, "0")).join("");
        }
        endpoint = `/v1/visual-share/${digest}`;
      }
      const options: RequestInit = { method };
      if (method === "PUT") {
        if (file) {
          const response = await fetch(`/v1/files/${file.sha256}`);
          if (!response.ok) throw new Error();
          options.body = await response.blob();
        } else options.body = html;
      }
      if (method === "DELETE") options.headers = { "X-Visual-Link": link!.path };
      const response = await fetch(endpoint + (method === "PUT" ? `?hours=${hours}` : ""), options);
      if (response.status === 503) { error = "Sharing isn’t configured on this engine."; return; }
      if (!response.ok) throw new Error();
      const result = await response.json();
      link = result.url ? result : undefined;
      if (method === "DELETE") notice = link ? "This link replaced the previous one." : "Link revoked.";
    } catch {
      error = "Couldn’t update sharing. Check the link status and try again.";
    } finally { busy = false; }
  }
</script>

<Modal title="Share visual" fit {onclose}>
  <div class="description">Anyone with the link can see this visual, its source and embedded data.</div>
  {#if error}
    <div role="alert">{error}</div>
  {:else if link}
    <input aria-label="Public link" readonly value={link.url} onclick={event => event.currentTarget.select()} />
    <div class="expiry">Expires {new Date(link.expires).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" })}</div>
  {:else}
    <div class="duration" role="group" aria-label="Link lifetime">
      {#each [1, 24, 168] as duration}
        <button aria-pressed={hours === duration} disabled={busy} onclick={() => hours = duration}>{duration === 168 ? "7 days" : duration === 1 ? "1 hour" : "24 hours"}</button>
      {/each}
    </div>
  {/if}
  {#if notice}<div role="status">{notice}</div>{/if}
  {#snippet actions()}
    {#if error}
      <button class="btn" disabled={busy} onclick={() => request("GET")}>Check status</button>
    {:else if link}
      <button class="btn ghost revoke" disabled={busy} onclick={() => request("DELETE")}>{busy ? "Revoking…" : "Revoke link"}</button>
      <button class="btn fill" disabled={busy} onclick={copy}><Icon name={copied ? "check" : "copy"} />{copied ? "Copied" : "Copy link"}</button>
    {:else}
      <button class="btn fill" disabled={busy} onclick={() => request("PUT")}><Icon name="link" />{busy ? "Working…" : "Create link"}</button>
    {/if}
  {/snippet}
</Modal>

<style>
  .description { margin-bottom: 14px; }
  .expiry, [role=status] { margin-top: 8px; color: var(--muted); }
  input, .duration { width: 100%; border: 1px solid var(--firm); background: var(--bg); border-radius: 9px; }
  input { font: inherit; padding: 9px; color: var(--text); }
  .duration { display: flex; padding: 3px; }
  .duration button { flex: 1; min-height: 32px; border: 0; background: transparent; border-radius: 6px; font: 500 14px var(--sans); color: inherit; }
  .duration button:hover, .duration button[aria-pressed=true] { background: var(--selected); }
  .duration button[aria-pressed=true] { color: var(--focus); }
  .btn { gap: 6px; }
  [role=alert], .btn.revoke { color: var(--danger); }
  .revoke { margin-right: auto; }
  @media (pointer:coarse) { .duration button { min-height: 40px; } }
</style>

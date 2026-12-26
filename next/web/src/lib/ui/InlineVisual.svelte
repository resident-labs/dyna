<script lang="ts" module>
  import type { PostResponse } from "../contract.gen.ts";
  import { createContext } from "svelte";
  import { theme } from "../theme.svelte.ts";
  import regular from "@fontsource/ibm-plex-sans/files/ibm-plex-sans-latin-400-normal.woff2?url";
  import medium from "@fontsource/ibm-plex-sans/files/ibm-plex-sans-latin-500-normal.woff2?url";
  import semibold from "@fontsource/ibm-plex-sans/files/ibm-plex-sans-latin-600-normal.woff2?url";
  import bold from "@fontsource/ibm-plex-sans/files/ibm-plex-sans-latin-700-normal.woff2?url";
  import mono from "@fontsource/jetbrains-mono/files/jetbrains-mono-latin-400-normal.woff2?url";

  export const [visualActions, setVisualActions] = createContext<{
    send: (text: string) => Promise<PostResponse>; canShare: () => boolean;
  }>();
  // Moving directly between out-of-process frames may skip pointerleave.
  let hovered = $state<string>();
  const heights = new Map<string, number>();
  export const visualHeight = (id: string) => heights.get(id) ?? 260;

  function palette() {
    const { mode, tokens: t, terminal } = theme();
    const fonts = getComputedStyle(document.documentElement);
    return { mode, faces: [regular, medium, semibold, bold, mono], tokens: {
      "--bg": t["--bg"], "--surface": t["--sidebar"], "--raised": t["--raised"], "--fg": t["--text"],
      "--muted": t["--muted"], "--border": t["--firm"], "--accent": t["--focus"], "--success": t["--success"],
      "--warning": t["--attention"], "--danger": t["--danger"], "--radius": "8px",
      "--font-sans": fonts.getPropertyValue("--sans"), "--font-mono": fonts.getPropertyValue("--mono"),
      ...Object.fromEntries([4, 2, 3, 5, 6, 1].map((color, i) => [`--chart-${i+1}`, terminal.ansi[color]])),
    } };
  }
</script>

<script lang="ts">
  import { untrack } from "svelte";
  import type { Attachment } from "../contract.gen.ts";
  import Icon from "./Icon.svelte";
  import VisualShare from "./VisualShare.svelte";
  const instance = $props.id();
  const { send: reply, canShare } = visualActions();
  let sharing = $state(false);

  let { file, html, title }: {
    file?: Attachment; html?: string; title?: string;
  } = $props();
  let label = $derived(title || file?.name || "Interactive visual");
  let id = $derived(file?.sha256 ?? html!);
  let path = $derived(`/v1/files/${file?.sha256 ?? "inline"}`);
  // Theme changes update the running document, never its URL.
  let url = $derived(`${path}?visual=1#${encodeURIComponent(JSON.stringify(untrack(palette)))}`);
  let height = $derived(visualHeight(id));
  let frame = $state<HTMLIFrameElement>();
  let dialog: HTMLDialogElement;
  let expanded = $state(false), ready = $state(false), source = $state(false);
  let raw = $derived(html), copied = $state(false), error = $state("");
  let pending = $state(""), sending = $state(false);

  function updateTheme() {
    frame?.contentWindow?.postMessage({ visual: "theme", value: palette() }, "*");
  }
  $effect(updateTheme);
  $effect(() => {
    if (hovered !== instance) return;
    const leave = () => hovered = undefined;
    window.addEventListener("pointermove", leave, { once: true });
    const target = frame?.contentWindow;
    return () => {
      window.removeEventListener("pointermove", leave);
      target?.postMessage({ visual: "leave" }, "*");
    };
  });
  function receive(event: MessageEvent) {
    if (!frame || event.source !== frame.contentWindow || event.origin !== "null") return;
    const { visual, value } = event.data ?? {};
    if (visual === "ready" && html !== undefined && !ready) {
      frame.contentWindow?.postMessage({ html }, "*");
    } else if (visual === "height" && Number.isFinite(value)) {
      if (!expanded) {
        height = Math.max(40, Math.min(1200, Math.ceil(value)));
        if (heights.size >= 1000) heights.clear();
        heights.set(id, height);
      }
      if (!ready) updateTheme();
      ready = true;
    } else if (visual === "hover") {
      if (value === true) hovered = instance;
      else if (hovered === instance) hovered = undefined;
    } else if (visual === "send" && navigator.userActivation.isActive && typeof value === "string" && value.trim() && !pending) {
      pending = value;
    } else if (visual === "key" && (value === "Escape" || value === "k" || value === "K")) {
      if (value === "Escape" && pending) { pending = ""; return; }
      if (expanded) {
        dialog.close();
        if (value === "Escape") return;
      }
      window.dispatchEvent(new KeyboardEvent("keydown", { key: value, ctrlKey: value !== "Escape" }));
    }
  }
  function closed() {
    expanded = false;
    frame?.contentWindow?.postMessage({ visual: "measure" }, "*");
  }
  function toggleSource() {
    source = !source;
    copied = false;
    error = "";
    if (source && raw === undefined) {
      void fetch(path).then(response => {
        if (!response.ok) throw new Error();
        return response.text();
      }).then(text => raw = text, () => error = "Could not load source.");
    }
  }
  function send() {
    sending = true;
    void reply(pending).then(() => {
      pending = error = "";
    }, () => error = "Could not send. Try again.").finally(() => sending = false);
  }
</script>

{#snippet confirmation()}
  {#if pending}
    <div class="confirm">
      <div>{pending}{#if error}<strong>{error}</strong>{/if}</div>
      <button disabled={sending} onclick={() => pending = error = ""}>Cancel</button>
      <button disabled={sending} onclick={send}>Send</button>
    </div>
  {/if}
{/snippet}

<svelte:window onmessage={receive} />
<div class="visual">
  <div class="frame" style:--height="{height}px">
    <dialog bind:this={dialog} aria-label={label} onclose={closed}>
      <iframe bind:this={frame} title={label} src={url} class:concealed={!ready || source}
        sandbox="allow-scripts allow-forms allow-downloads allow-popups allow-popups-to-escape-sandbox allow-modals"
        allow="clipboard-write; fullscreen" referrerpolicy="no-referrer"></iframe>
      {#if source}
        <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
        <div class="source" role="region" aria-label="HTML source" tabindex="0">{raw ?? error}</div>
      {/if}
      <div class="actions" class:shown={source || expanded || hovered === instance}>
        {#if canShare()}<button title="Share visual" onclick={() => sharing = true}><Icon name="link" /></button>{/if}
        {#if source && raw !== undefined}
          <button title={copied ? "Copied" : "Copy HTML"} onclick={() => navigator.clipboard.writeText(raw!).then(() => copied = true, () => error = "Could not copy.")}><Icon name={copied ? "check" : "copy"} /></button>
        {/if}
        <button title="Source" aria-pressed={source} onclick={toggleSource}><Icon name="code" /></button>
        <button title={expanded ? "Close" : "Expand"} onclick={() => { if (expanded) dialog.close(); else { expanded = true; dialog.showModal(); } }}><Icon name={expanded ? "close" : "maximize"} /></button>
      </div>
      {#if source && raw !== undefined && error}<div role="alert">{error}</div>{/if}
      {#if sharing}<VisualShare {file} {html} onclose={() => sharing = false} />{/if}
      {#if expanded}{@render confirmation()}{/if}
    </dialog>
  </div>
  {#if !expanded}{@render confirmation()}{/if}
</div>

<style>
  .visual { width: 100%; min-width: 0; margin-block: 8px; }
  .frame { height: var(--height); }
  dialog { display: block; position: relative; width: 100%; height: 100%; max-width: none; max-height: none; padding: 0; margin: 0; border: 0; background: transparent; color: var(--text); }
  dialog:modal { position: fixed; inset: 0; height: 100dvh; background: var(--bg); }
  iframe { display: block; width: 100%; height: 100%; border: none; color-scheme: inherit; }
  .concealed { visibility: hidden; }
  .source { position: absolute; inset: 0; overflow: auto; white-space: pre-wrap; overflow-wrap: anywhere; font: 13px/1.5 var(--mono); padding: 42px 12px 12px; background: var(--sidebar); border-radius: 8px; }
  .actions, .confirm { position: absolute; display: flex; align-items: center; padding: 3px; border: 1px solid var(--firm); background: color-mix(in srgb, var(--raised) 86%, transparent); backdrop-filter: blur(12px); box-shadow: 0 2px 8px var(--shadow-sm); }
  [role=alert] { position: absolute; inset: 10px auto auto 12px; color: var(--danger); }
  .actions { top: 4px; right: 4px; border-radius: 24px; }
  button { display: grid; place-items: center; min-width: 30px; height: 30px; border: 0; padding: 0 6px; border-radius: 18px; color: var(--muted); background: transparent; font: 500 13px var(--sans); }
  button:hover, button[aria-pressed=true] { color: var(--text); background: var(--selected); }
  button:focus-visible { outline: 2px solid var(--focus); }
  .confirm { position: relative; margin-top: 6px; padding-left: 10px; gap: 4px; border-radius: 12px; font-size: 14px; }
  dialog:modal .confirm { position: absolute; inset: auto 8px 8px; }
  .confirm div { flex: 1; max-height: 7em; overflow: auto; overflow-wrap: anywhere; white-space: pre-wrap; }
  .confirm button:last-child { color: var(--focus); }
  @media (hover:hover) and (pointer:fine) {
    dialog:not(:hover) .actions:not(.shown):not(:has(:focus-visible)) { opacity: 0; pointer-events: none; }
  }
  @media (pointer:coarse) {
    /* Touch has no hover. Give the controls their own row rather than covering the visual's controls. */
    .frame { height: calc(max(56px, var(--height)) + 44px); }
    dialog { display: grid; grid-template-rows: auto minmax(0, 1fr) auto; }
    dialog:modal { padding: env(safe-area-inset-top) env(safe-area-inset-right) env(safe-area-inset-bottom) env(safe-area-inset-left); }
    .actions { grid-row: 1; position: static; justify-self: end; padding: 0; border: 0; background: none; box-shadow: none; backdrop-filter: none; }
    iframe, .source { grid-area: 2 / 1; min-width: 0; }
    .source { position: static; padding: 12px; }
    dialog:modal .confirm { position: static; grid-row: 3; }
    button { min-width: 44px; height: 44px; }
  }
</style>

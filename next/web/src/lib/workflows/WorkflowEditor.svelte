<script lang="ts">
  import { onMount } from "svelte";
  import { APIError, call } from "../client.ts";
  import type { Workflow2Run, Workflow2ScriptResponse } from "../contract.gen.ts";
  import { confirm, confirmations } from "../modal.ts";
  import { live } from "./workflow.ts";
  import type { createEditor } from "./workflow-editor.ts";
  import Icon from "../ui/Icon.svelte";
  import Modal from "../ui/Modal.svelte";

  let { run, opener, onclose, onapply }: {
    run: Workflow2Run; opener: HTMLElement | undefined; onclose: () => void; onapply: (version: number) => void;
  } = $props();
  let parent: HTMLElement;
  let editor = $state.raw<ReturnType<typeof createEditor>>();
  let source = $state.raw<Workflow2ScriptResponse>();
  let loading = $state(true), applying = $state(false), problem = $state("");
  let dirty = $state(false), canUndo = $state(false), canRedo = $state(false);
  let refused = $state<"stale" | "conflict">();
  // The action is the one the owner opened, never a restart inferred from an incoming event.
  let restart = $derived(source && !live(source));
  let stale = $derived(refused === "stale" || (source && run.version > source.version));
  let ended = $derived(source && live(source) && run.version === source.version && !live(run));
  let refresh = $derived(stale || ended || refused === "conflict");
  let canApply = $derived(dirty && !applying && !loading && !refresh);
  let disposed = false;

  async function load() {
    loading = true; problem = "";
    try {
      const [next, module] = await Promise.all([call("workflow.script", { run: run.run }), import("./workflow-editor.ts")]);
      if (disposed) return;
      // A state-only refresh keeps the very same document, selection and undo stack. Never rebase a draft onto a newer script.
      if (source?.version !== next.version) {
        if (dirty && !await confirm({ title: `Open version ${next.version}?`, message: "This discards your draft. Cancel to copy your edits first.", action: "Discard and open" })) return;
        editor?.destroy();
        dirty = canUndo = canRedo = false;
        editor = module.createEditor(parent, next.script, (changed, undo, redo) => {
          dirty = changed; canUndo = undo; canRedo = redo; if (!refused) problem = "";
        });
      }
      source = next; refused = undefined;
    } catch (error) { problem = error instanceof APIError ? error.message : "The script editor did not load."; }
    finally { loading = false; }
  }
  async function apply() {
    if (!source || !editor || !canApply) return;
    applying = true; problem = "";
    try {
      const result = await call("workflow.apply", { run: run.run, version: source.version, script: editor.script(), restart: !live(source) });
      onapply(result.version);
      onclose();
    } catch (error) {
      const code = error instanceof APIError ? error.detail.code : undefined;
      if (code === "stale" || code === "conflict") refused = code;
      problem = error instanceof APIError ? error.message : "Could not apply the script. Try again.";
    } finally { applying = false; }
  }
  async function dismiss() {
    if (applying || confirmations.current) return;
    if (!dirty || await confirm({ title: "Discard your changes?", message: "This draft is only in the editor.", action: "Discard changes" })) onclose();
  }
  // Like the node drawer, Back closes just this layer. No source, not even a draft, goes into history or storage.
  function remember() { history.pushState({ ...history.state, scriptEditor: run.run }, ""); }
  function back() {
    if (dirty || applying) remember();
    if (!confirmations.cancel()) void dismiss();
  }
  onMount(() => {
    if (!history.state?.scriptEditor) remember();
    void load();
    return () => {
      disposed = true;
      editor?.destroy();
      if (history.state?.scriptEditor === run.run) history.back();
    };
  });
  $effect(() => {
    if (!dirty) return;
    const warn = (event: BeforeUnloadEvent) => event.preventDefault();
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  });
</script>

<svelte:window onpopstate={back} />
<Modal title={run.name} count={source && `v${source.version}`} wide fill guarded {opener} busy={applying} onclose={dismiss}>
  {#snippet tools()}
    {#if editor}
      <div class="tools">
        <button type="button" aria-label="Undo" title="Undo" disabled={!canUndo || applying} onclick={() => editor?.undo()}><Icon name="undo" /></button>
        <button type="button" aria-label="Redo" title="Redo" disabled={!canRedo || applying} onclick={() => editor?.redo()}><Icon name="undo" /></button>
        <button type="button" aria-label="Find" title="Find" disabled={applying} onclick={() => editor?.find()}><Icon name="search" size={18} /></button>
      </div>
    {/if}
  {/snippet}
  {#if !editor}
    <div class="notice">
      {#if loading}<span role="status">Loading script…</span>
      {:else}<span role="alert">{problem}</span><button type="button" class="btn" onclick={load}>Try again</button>{/if}
    </div>
  {/if}
  <div class="script" class:empty={!editor} bind:this={parent} inert={applying}></div>
  {#if editor && !applying && (refresh || problem)}
    <div class="notice">
      <span role="alert">{problem || (stale ? "The script changed. Your draft is still here." : "This run ended. Review before restarting.")}</span>
      {#if refresh}<button type="button" class="btn" disabled={loading} onclick={load}>{loading ? "Loading…" : stale ? "Open latest" : ended ? "Review restart" : "Refresh"}</button>{/if}
    </div>
  {/if}
  {#snippet actions()}
    <p>{#if source && !restart && !ended}Current work keeps running.{" "}{/if}Matching agent results are reused. Commands may run again.</p>
    <button type="button" class="btn fill" disabled={!canApply} onclick={apply}>{applying ? "Applying…" : restart ? "Apply & restart" : "Apply changes"}</button>
  {/snippet}
</Modal>

<style>
  .tools { display: flex; gap: 2px; }
  .tools button { all: unset; display: grid; place-items: center; width: 32px; height: 32px; border-radius: 6px; color: var(--muted); cursor: pointer; }
  .tools button[aria-label="Redo"] :global(svg) { transform: scaleX(-1); }
  .tools button:disabled { opacity: .45; cursor: default; }
  .tools button:hover:enabled { background: var(--hover); color: var(--text); }
  .tools button:focus-visible, .btn:focus-visible { outline: 2px solid var(--focus); }
  p { flex: 1; align-self: center; margin: 0; font-size: 13px; color: var(--muted); }
  .notice { display: flex; align-items: center; justify-content: space-between; gap: 8px; max-height: 30%; overflow-y: auto; padding: 10px 16px; border-top: 1px solid var(--line); font-size: 13px; }
  .notice:first-child { flex: 1; max-height: none; border: none; justify-content: center; }
  [role="alert"] { color: var(--danger); white-space: pre-wrap; }
  .script { flex: 1; min-height: 0; background: var(--bg); }
  .script.empty { flex: none; }
  @media (max-width: 760px) {
    .tools button { width: 40px; height: 40px; }
    .btn { min-height: 38px; }
  }
  @media (max-width: 520px) {
    p { flex-basis: 100%; }
    .btn.fill { width: 100%; }
  }
</style>

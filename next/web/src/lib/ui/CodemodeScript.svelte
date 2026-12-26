<script lang="ts">
  import DOMPurify from "dompurify";
  import type { Snippet } from "svelte";
  import type { TranscriptItem, TranscriptCall } from "../contract.gen.ts";
  import { elapsed, stepTime, stepTitle } from "../steps.ts";
  import { formatTimelineDuration } from "../timeline.ts";
  import { highlight } from "../highlight.ts";
  import Icon from "./Icon.svelte";
  import TranscriptIcon from "./TranscriptIcon.svelte";
  import StatusPill from "./StatusPill.svelte";

  let { item, ended, now, chunks, ontoggle, retry }: {
    item: TranscriptItem; ended: boolean; now: number; chunks: Record<string, string>;
    ontoggle: (open: boolean) => void; retry: Snippet;
  } = $props();
  let allCalls = $state(false), allScript = $state(false), allOutput = $state(false);
  let copyState: "copy" | "check" | "warning" = $state("copy");
  let script = $derived(chunks[item.id + "/script"] ?? item.script ?? "");
  let output = $derived(chunks[item.id + "/output"] ?? item.output ?? "");
  let lines = $derived(script.split("\n"));
  let outputLines = $derived(output.split("\n"));
  let highlighted: string[] = $state([]);
  $effect(() => {
    const source = allScript ? lines : lines.slice(0, 12);
    let valid = true;
    void Promise.all(source.map(line => highlight(line, "javascript"))).then(result => {
      if (valid) highlighted = result.map(line => DOMPurify.sanitize(line));
    });
    return () => { valid = false; };
  });
  let open = $state(false);
  let running = $derived(!item.ended && !ended);
  let calls = $derived(item.calls ?? []);
  let actions = $derived(calls.length + (item.callsOmitted ?? 0));
  type Row = { calls: TranscriptCall[]; title: ReturnType<typeof stepTitle> };
  function toRows(shown: TranscriptCall[]): Row[] {
    const result: Row[] = [];
    for (const call of shown) {
      const title = stepTitle({ tool: call.tool, label: call.target ?? "" });
      const last = result.at(-1);
      if (title.kind === "read" && last?.title.kind === "read" && call.status === "ok" && last.calls.every(c => c.status === "ok")) last.calls.push(call);
      else result.push({ calls: [call], title });
    }
    return result;
  }
  let rows = $derived(toRows(calls.filter((call, index) => allCalls || calls.length <= 6 || index < 5 || call.status === "error")));
  // A closed script still shows what failed in it.
  let failedRows = $derived(toRows(calls.filter(call => call.status === "error")));
  function copy() {
    navigator.clipboard.writeText(script).then(() => copyState = "check", () => copyState = "warning").then(() => setTimeout(() => copyState = "copy", 1500));
  }
</script>

{#snippet action(row: Row)}
  {@const target = row.calls.map(call => call.target).filter(Boolean).join(", ")}
  {@const base = target.lastIndexOf("/") + 1}
  <div class="call">
    <div class="call-line"><span class="slot"><TranscriptIcon kind={["run", "search", "read", "edit", "write"].includes(row.title.kind) ? row.title.kind : "read"} /></span>
      <span>{row.title.kind === "tool" ? `Called ${row.title.verb.toLowerCase()}` : row.title.verb}</span>
      <span class="target">{target.slice(0, base)}<wbr />{target.slice(base)}</span>
      {#if row.calls[0].status === "error"}<StatusPill tone="failed" label="Failed" word />{:else if row.calls[0].status === "cancelled"}<span>Stopped</span>{/if}
      {#if row.calls.some(call => call.durationMs !== undefined)}<span class="time">{formatTimelineDuration(row.calls.reduce((sum, call) => sum + (call.durationMs ?? 0), 0))}</span>{/if}
    </div>
    {#if row.calls[0].status === "error" && row.calls[0].error}<div class="error">{row.calls[0].error.split("\n")[0]}</div>{/if}
  </div>
{/snippet}

<div class="script-group">
  <details bind:open ontoggle={event => ontoggle(event.currentTarget.open)}>
    <summary><span class="slot">{#if running}<span class="spinner" aria-label="Working" role="img"></span>{:else}<Icon name="prompt" size={14} />{/if}</span>
      <span class="title">{item.title || (running ? "Running script" : "Ran a script")}</span>
      {#if actions}<span class="count">{actions} {actions === 1 ? "action" : "actions"}</span>{/if}
      {#if item.failed}<StatusPill tone="failed" label="Failed" word />{/if}
      <span class="time">{running ? elapsed(item.at, now) : stepTime({ started: item.at, ended: item.ended })}</span>
      <span class="chevron"><Icon name="chevron" size={14} /></span>
    </summary>
    <div class="body">
      {#each rows as row}{@render action(row)}{/each}
      {#if !allCalls && calls.length > 6}<button class="more" onclick={() => allCalls = true}>Show all {calls.length}</button>{/if}
      {#if item.callsOmitted}<div class="more">{item.callsOmitted} more actions not shown</div>{/if}
      {@render retry()}
      <div class="heading">Script <button class="copy" aria-label={copyState === "copy" ? "Copy code" : copyState === "check" ? "Copied" : "Could not copy"} onclick={copy}><Icon name={copyState} size={14} /></button></div>
      <pre>{#each (allScript ? lines : lines.slice(0, 12)) as line, index}<span class="number">{index + 1}</span> <span>{#if highlighted[index] !== undefined}{@html highlighted[index]}{:else}{line}{/if}</span>{"\n"}{/each}</pre>
      {#if lines.length > 12 && !allScript}<button onclick={() => allScript = true}>Show all</button>{/if}
      {#if output}<div class="heading">Output</div><pre>{(allOutput ? outputLines : outputLines.slice(0, 12)).join("\n")}</pre>{#if outputLines.length > 12 && !allOutput}<button onclick={() => allOutput = true}>Show all</button>{/if}{/if}
    </div>
  </details>
  {#if !open}{#each failedRows as row}<div class="body">{@render action(row)}</div>{/each}{/if}
  {#if item.failed && output && !open}<div class="error">{outputLines[0]}</div>{/if}
</div>

<style>
  .call-line, summary { display: flex; align-items: center; gap: 6px; min-height: 24px; }
  summary { cursor: pointer; list-style: none; }
  summary::-webkit-details-marker { display: none; }
  summary:hover { color: var(--text); background: var(--hover); }
  .title { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .count { flex: none; font-size: 11px; white-space: nowrap; }
  .slot { display: inline-flex; flex: none; width: 24px; justify-content: center; }
  .target { font-family: var(--mono); color: var(--text); overflow-wrap: anywhere; }
  .time, .chevron { margin-left: auto; white-space: nowrap; }
  .time + .chevron { margin-left: 0; }
  .spinner { width: 12px; height: 12px; border: 1.5px solid currentColor; border-top-color: transparent; border-radius: 50%; animation: spin 1s linear infinite; }
  @keyframes spin { to { transform: rotate(360deg); } }
  @media (prefers-reduced-motion: reduce) { .spinner { animation: none; } }
  details[open] .chevron { transform: rotate(180deg); }
  .time { font-size: 11px; font-variant-numeric: tabular-nums; }
  .error { margin-left: 30px; color: var(--danger); overflow-wrap: anywhere; }
  .body { margin-left: 30px; }
  .heading { display: flex; align-items: center; margin: 8px 0; }
  .copy { margin-left: auto; width: 24px; height: 24px; display: grid; place-items: center; }
  pre { margin: 0; padding: 10px; background: var(--sidebar); border: 1px solid var(--line); border-radius: 6px; white-space: pre-wrap; overflow-wrap: anywhere; color: var(--text); font: 12.5px/1.5 var(--mono); }
  .number { color: var(--muted); user-select: none; }
  button { border: 0; background: none; color: var(--muted); font: inherit; cursor: pointer; }
  button:hover { color: var(--text); }
  button:focus-visible, summary:focus-visible { outline: 2px solid var(--focus); }
  .more { margin-left: 30px; }
  @media (pointer: coarse) {
    summary, button { min-height: 44px; }
    .copy { width: 44px; height: 44px; }
    summary { display: grid; grid-template-columns: 24px auto auto 1fr 14px; row-gap: 0; padding-block: 4px; }
    .title { grid-column: 2 / -2; }
    details[open] .title { white-space: normal; overflow-wrap: anywhere; }
    .chevron { grid-area: 1 / -2; }
    .count { grid-area: 2 / 2; }
    summary :global(.status) { grid-area: 2 / 3; }
    summary .time { grid-area: 2 / 4; }
    .call-line { align-items: baseline; }
    .target { font-size: 12.5px; }
    .body { margin-left: 0; }
    .heading { margin-block: 4px; }
  }
</style>

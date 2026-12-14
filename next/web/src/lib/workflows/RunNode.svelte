<script lang="ts">
  import type { Workflow2Node } from "../contract.gen.ts";
  import { NODE_H, NODE_W } from "./graph-layout.ts";
  import { exitCode, nodeSub, nodeWords, span } from "./workflow.ts";
  import StatusPill from "../ui/StatusPill.svelte";

  // One node of a run's graph, as a card in Ari's reference: its label, where it sits (phase · lane · profile), and its state with
  // its time or tool calls. A command is terminal-styled with its exit code; a queued node waits dimmed; a running one is ringed in
  // the working tone. The card is a button that opens the node's drawer.
  let { node, x, y, now, selected, onopen }: { node: Workflow2Node; x: number; y: number; now: number; selected: boolean; onopen: (key: string) => void } = $props();
  let words = $derived(nodeWords[node.state]);
  let exec = $derived(node.kind === "exec");
  let code = $derived(exec && node.state === "failed" ? exitCode(node.reason) : undefined);
  // Elapsed while it runs and once it ends; a queued node has not started.
  let time = $derived(node.state === "queued" ? "" : span(node.started, node.ended, now));
  let sub = $derived(nodeSub(node));
</script>

<button type="button" class="node" class:exec class:selected data-key={node.key} data-state={node.state} style:left="{x}px" style:top="{y}px" style:width="{NODE_W}px" style:height="{NODE_H}px"
  aria-pressed={selected} aria-label={`${node.label}, ${words}${time ? `, ${time}` : ""}`} title={node.label} onclick={() => onopen(node.key)}>
  <span class="label">{#if exec}<span class="prompt" aria-hidden="true">$</span>{/if}{node.label}</span>
  {#if sub}<span class="sub">{sub}</span>{/if}
  <span class="foot">
    {#if node.state === "running"}<StatusPill tone="working" label="Running" />{:else if node.state === "failed"}<StatusPill tone="failed" label={code === undefined ? "Failed" : `Exit ${code}`} />{:else}<span class="word">{words}</span>{/if}
    <span class="figures">{#if !exec && node.toolCalls}<span>{node.toolCalls} {node.toolCalls === 1 ? "tool" : "tools"}</span>{/if}{#if time}<span>{time}</span>{/if}</span>
  </span>
</button>

<style>
  /* A card on the graph's layer: 12 px radius (design-taste), the raised surface, the low-alpha line. */
  .node { all: unset; box-sizing: border-box; position: absolute; display: flex; flex-direction: column; justify-content: center; gap: 1px; padding: 6px 12px;
    border: 1px solid var(--line); border-radius: 12px; background: var(--raised); color: var(--text); cursor: pointer; }
  /* Animate hover entry only. Crossing the block zoom threshold changes every card at once. */
  .node:hover { background: color-mix(in oklab, var(--raised), var(--text) 5%); border-color: var(--firm); transition: border-color 150ms ease-out, background 150ms ease-out; }
  .node:focus-visible { outline: 2px solid var(--focus); outline-offset: 2px; }
  .node.selected { border-color: var(--focus); box-shadow: 0 0 0 1px var(--focus); }
  .node[data-state="running"] { border-color: color-mix(in oklab, var(--success) 45%, transparent); }
  .node[data-state="failed"] { border-color: color-mix(in oklab, var(--danger) 45%, transparent); }
  .node[data-state="queued"] { opacity: 0.7; border-style: dashed; border-color: var(--firm); }
  .node[data-state="stopped"] .label { color: var(--muted); }
  .node.exec { background: var(--sidebar); }
  .node.exec .label { font-family: var(--mono); font-size: 12px; font-weight: 500; }
  .prompt { margin-right: 6px; color: var(--muted); }
  .label, .sub { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .label { font-size: 13px; font-weight: 600; line-height: 18px; }
  .sub { color: var(--muted); font-size: 11.5px; line-height: 15px; }
  .foot { display: flex; align-items: center; gap: 8px; min-width: 0; margin-top: 3px; line-height: 16px; }
  .foot :global(.status) { font-size: 11.5px; }
  .word { color: var(--muted); font-size: 11.5px; font-weight: 500; }
  .figures { display: flex; gap: 8px; margin-left: auto; color: var(--muted); font-size: 11.5px; font-variant-numeric: tabular-nums; white-space: nowrap; }
</style>

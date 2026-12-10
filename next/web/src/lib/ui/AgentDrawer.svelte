<script lang="ts">
  import { tick, untrack } from "svelte";
  import { APIError, call } from "../client.ts";
  import type { TranscriptItem, TranscriptPart, Workflow2Node, Workflow2NodeResponse, Workflow2Run } from "../contract.gen.ts";
  import { deriveTimelineGroups } from "../timeline.ts";
  import { tokenDetail, tokens } from "../workflow.ts";
  import { execResult, live, nodeWords, resultOf, span } from "../workflow2.ts";
  import AgentRead from "./AgentRead.svelte";
  import Icon from "./Icon.svelte";
  import Markdown from "./Markdown.svelte";
  import PostData from "./PostData.svelte";
  import StatusPill from "./StatusPill.svelte";
  import TranscriptWorkRow from "./TranscriptWorkRow.svelte";

  // A node's drawer over the graph: who it is and how it stands, what it was asked, its live transcript (the thread's own rows, read
  // by its agent's ID as the advisor's are), and what it returned or why it failed. A command shows its command and output. At the
  // foot, a running agent takes steering and can be stopped; a named agent that waits reads steering at its next turn.
  let { run, node, now, operate, onclose }: { run: Workflow2Run; node: Workflow2Node; now: number; operate: boolean; onclose: () => void } = $props();

  let detail = $state<Workflow2NodeResponse>();
  let detailFailed = $state(false);
  // The prompt, result and raw text: read on open, and again when the node ends.
  $effect(() => {
    const { run: id, key, state } = node;
    void state;
    detailFailed = false;
    call("workflow2.node", { run: id, key }).then(answer => { if (node.key === key) detail = answer; }, () => { if (node.key === key) detailFailed = true; });
  });
  let exec = $derived(node.kind === "exec");
  let output = $derived(exec ? execResult(detail?.result) : undefined);
  let result = $derived(!exec && node.state === "done" ? resultOf(detail?.result) : undefined);
  let running = $derived(node.state === "running");
  let time = $derived(node.state === "queued" ? "" : span(node.started, node.ended, now));
  // A running agent takes steering now; a named one of a live run that waits reads it at its next turn.
  let steerable = $derived(operate && node.kind === "agent" && live(run) && (running || (!!node.name && node.state !== "queued")));
  let stoppable = $derived(operate && (running || node.state === "queued"));

  let text = $state("");
  let busy = $state(false);
  let sent = $state("");
  let problem = $state("");
  $effect(() => { void node.key; untrack(() => { text = ""; sent = ""; problem = ""; }); });
  async function steer(event: SubmitEvent) {
    event.preventDefault();
    const message = text.trim();
    if (!message || busy) return;
    busy = true; problem = ""; sent = "";
    try {
      await call("workflow2.steer", { run: run.run, node: running ? node.key : node.name, text: message });
      text = ""; sent = message;
    } catch (error) { problem = error instanceof APIError ? error.detail.message : "Your message did not reach the engine. Try again."; }
    finally { busy = false; }
  }
  let stopping = $state(false);
  async function stop() {
    stopping = true; problem = "";
    await call("workflow2.stop", { run: run.run, node: node.key }).catch((error: unknown) => { problem = error instanceof APIError ? error.detail.message : "The stop did not reach the engine. Try again."; });
    stopping = false;
  }
  $effect(() => { if (!running && node.state !== "queued") stopping = false; });

  let panel: HTMLElement | undefined = $state();
  // Focus moves into the drawer when it opens on a node, so Escape and the keyboard act in it.
  $effect(() => { void node.key; void tick().then(() => panel?.querySelector<HTMLElement>(".close")?.focus({ focusVisible: false } as FocusOptions)); });
</script>

{#snippet said(item: TranscriptItem, chunks: Record<string, string>, load: (item: TranscriptItem, part: TranscriptPart) => Promise<void>)}
  {#if item.kind === "steer"}<span class="who">You steered</span>{:else if item.kind === "post"}<span class="who">Posted to {run.name}'s owner</span>{/if}
  <Markdown rhythm="thread" text={chunks[item.id + "/text"] ?? item.text ?? ""} />
  {#if item.more && chunks[item.id + "/text"] === undefined}<button type="button" class="more" onclick={() => void load(item, "text")}>Show all</button>{/if}
{/snippet}

<aside class="drawer" bind:this={panel} aria-label={`${node.label}`}>
  <header>
    <div class="title">
      <h2 class:mono={exec}>{node.label}</h2>
      <p class="facts">
        {#if running}<StatusPill tone="working" label="Running" />{:else if node.state === "failed"}<StatusPill tone="failed" label="Failed" />{:else}<span>{nodeWords[node.state]}</span>{/if}
        {#if node.name}<span title="A named agent keeps its conversation across items">{node.name}</span>{/if}
        {#if node.profile}<span>{node.profile}</span>{/if}
        {#if time}<span>{time}</span>{/if}
        {#if node.toolCalls}<span>{node.toolCalls} {node.toolCalls === 1 ? "tool call" : "tool calls"}</span>{/if}
        {#if tokens(node.usage)}<span title={tokenDetail(node.usage)}>{tokens(node.usage)} tokens</span>{/if}
      </p>
      {#if node.branch || node.commit}<p class="facts code">{#if node.branch}<span>{node.branch}</span>{/if}{#if node.commit}<span>{node.commit.slice(0, 7)}</span>{/if}</p>{/if}
    </div>
    <button type="button" class="close" aria-label="Close" title="Close" onclick={onclose}><Icon name="close" size={16} /></button>
  </header>

  <div class="body">
    {#if node.state === "failed" && node.reason}<div class="failure" role="status"><span class="slot"><Icon name="warning" size={16} /></span><p>{node.reason[0].toUpperCase() + node.reason.slice(1)}</p></div>
    {:else if node.state === "stopped"}<p class="muted">{node.reason || "Stopped."}</p>{/if}

    {#if exec}
      <!-- The title is the command; a longer one, or a script, shows whole here. -->
      {#if detail?.detail && detail.detail !== node.label}<section><h3>Command</h3><pre class="block">{detail.detail}</pre></section>{/if}
      {#if output}
        <section>
          <h3>Output <span class="count">exit {output.code}</span></h3>
          {#if output.stdout}<pre class="block out">{output.stdout}</pre>{/if}
          {#if output.stderr}<pre class="block err">{output.stderr}</pre>{/if}
          {#if !output.stdout && !output.stderr}<p class="muted">No output.</p>{/if}
        </section>
      {:else if running}<p class="muted">Running. Its output shows when it ends.</p>{/if}
    {:else}
      {#if detail?.detail}
        <details class="prompt"><summary><Icon name="chevron" size={12} />Prompt</summary><pre class="block">{detail.detail}</pre></details>
      {/if}
      {#if node.state === "queued"}<p class="muted">It waits for a free agent slot in the box.</p>
      {:else}
      <section>
        <h3>Transcript</h3>
        {#if node.agent}
          {#key node.agent}<AgentRead session={run.session} id={node.agent} {running} oncount={() => {}}>
            {#snippet children(turn, chunks, load)}
              <!-- The thread's own rows: work folds into the tool list, and what the agent wrote reads as a message. -->
              <div class="transcript">{#each deriveTimelineGroups(turn.items ?? []) as group (group.id)}
                {#if group.kind === "work"}<TranscriptWorkRow items={group.items} ended={!running} started={turn.started} {now} {chunks} onload={load} onopen={() => {}} session={run.session} onmedia={() => {}} />
                {:else if group.kind === "posts"}{#each group.item.posts ?? [] as post (post.id)}<div class="said">{@render said(post, chunks, load)}</div>{/each}
                {:else if group.item.kind === "text" || group.item.kind === "post" || group.item.kind === "steer"}<div class="said" class:steer={group.item.kind === "steer"}>{@render said(group.item, chunks, load)}</div>{/if}
              {/each}</div>
            {/snippet}
          </AgentRead>{/key}
        {:else}<p class="muted">No transcript yet.</p>{/if}
      </section>
      {/if}
      {#if result && "text" in result}<section><h3>Result</h3><div class="result"><Markdown rhythm="thread" text={result.text} /></div></section>
      {:else if result}<section><h3>Result</h3><PostData value={result.json} /></section>{/if}
      {#if node.state === "failed" && detail?.rawText}<section><h3>Last reply</h3><pre class="block">{detail.rawText}</pre></section>{/if}
    {/if}
  </div>

  {#if steerable || stoppable || problem}
    <footer>
      {#if steerable}
        <form class="steer" onsubmit={steer}>
          <label for="agent-steer">{running ? "Steer this agent" : `Message ${node.name}`}</label>
          <div class="row">
            <textarea id="agent-steer" rows="1" bind:value={text} readonly={busy} placeholder={running ? "Tell it what to do differently" : "Tell it what to do next"}
              oninput={() => { sent = ""; problem = ""; }}
              onkeydown={event => { if (event.key === "Enter" && !event.shiftKey && !event.isComposing && matchMedia("(hover: hover)").matches) { event.preventDefault(); event.currentTarget.form?.requestSubmit(); } }}></textarea>
            <button type="submit" class="btn" disabled={busy || !text.trim()}>{busy ? "Sending…" : "Send"}</button>
          </div>
          <p class="help" role="status">{#if sent}<span class="sent">{running ? "Sent" : "Queued for its next turn"}: {sent}</span>{:else}{running ? "Only this agent gets your message." : "Queued for its next turn."}<span class="keys">{" "}Enter to send · Shift+Enter for a new line</span>{/if}</p>
        </form>
      {/if}
      {#if problem}<p class="problem" role="alert">{problem}</p>{/if}
      {#if stoppable}<button type="button" class="btn stop" disabled={stopping} onclick={stop}><Icon name="stop" size={14} />{stopping ? "Stopping…" : running ? "Stop this agent" : "Cancel this agent"}</button>{/if}
    </footer>
  {/if}
</aside>

<style>
  /* A side panel over the graph (design-taste: raised surface, 16 px for floating windows); full screen on a phone. */
  .drawer { position: absolute; top: 12px; right: 12px; bottom: 12px; z-index: 3; display: flex; flex-direction: column; width: min(560px, calc(100% - 24px)); min-height: 0;
    background: var(--raised); border: 1px solid var(--line); border-radius: 16px; box-shadow: 0 12px 32px var(--shadow-lg); overflow: hidden; }
  @media (max-width: 640px) { .drawer { inset: 0; width: auto; border: 0; border-radius: 0; } }
  header { display: flex; align-items: flex-start; gap: 8px; padding: 14px 12px 12px 18px; border-bottom: 1px solid var(--line); }
  .title { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 4px; }
  h2 { margin: 0; font-size: 16px; font-weight: 600; line-height: 1.35; overflow-wrap: anywhere; display: -webkit-box; -webkit-box-orient: vertical; -webkit-line-clamp: 3; line-clamp: 3; overflow: hidden; }
  h2.mono { font-family: var(--mono); font-size: 14px; }
  .facts { display: flex; flex-wrap: wrap; align-items: center; gap: 2px 12px; margin: 0; color: var(--muted); font-size: 12.5px; font-variant-numeric: tabular-nums; }
  .facts.code { font-family: var(--mono); font-size: 12px; overflow-wrap: anywhere; }
  .close { all: unset; flex: none; display: grid; place-items: center; width: 28px; height: 28px; border-radius: 6px; color: var(--muted); cursor: pointer; }
  .close:hover { background: var(--hover); color: var(--text); }
  .close:focus-visible { outline: 2px solid var(--focus); }
  @media (hover: none) { .close { width: 40px; height: 40px; } }
  .body { flex: 1; min-height: 0; overflow-y: auto; display: flex; flex-direction: column; gap: 18px; padding: 16px 18px 20px; }
  section { min-width: 0; }
  h3 { display: flex; align-items: baseline; gap: 8px; margin: 0 0 8px; font-size: 14px; font-weight: 600; line-height: 1.25; }
  .count { color: var(--muted); font-size: 12.5px; font-weight: 400; font-variant-numeric: tabular-nums; }
  p { margin: 0; overflow-wrap: anywhere; line-height: 1.45; }
  .muted { color: var(--muted); font-size: 13.5px; }
  .block { margin: 0; padding: 10px 12px; max-height: 360px; overflow: auto; border: 1px solid var(--line); border-radius: 8px; background: var(--bg);
    font: 12px/1.6 var(--mono); white-space: pre-wrap; overflow-wrap: anywhere; }
  .err { color: var(--danger); margin-top: 6px; }
  .prompt summary { display: inline-flex; align-items: center; gap: 6px; padding: 2px 6px 2px 2px; border-radius: 6px; color: var(--muted); font-size: 13px; font-weight: 500; cursor: pointer; list-style: none; }
  .prompt summary::-webkit-details-marker { display: none; }
  .prompt summary:hover { color: var(--text); background: var(--hover); }
  .prompt summary :global(svg) { transform: rotate(-90deg); transition: transform 150ms ease-out; }
  .prompt[open] summary :global(svg) { transform: none; }
  .prompt .block { margin-top: 8px; }
  .result { font-size: 14px; }
  .transcript { display: flex; flex-direction: column; gap: 10px; min-width: 0; }
  .said { font-size: 14px; min-width: 0; }
  .said.steer { padding: 6px 10px; border-radius: 8px; background: var(--hover); }
  .who { display: block; color: var(--muted); font-size: 12px; font-weight: 500; }
  .more { all: unset; color: var(--muted); font-size: 12.5px; cursor: pointer; text-decoration: underline; text-underline-offset: 2px; }
  .failure { display: flex; gap: 6px; font-size: 14px; line-height: 22px; }
  .failure p { white-space: pre-wrap; line-height: 22px; }
  .slot { display: inline-flex; flex: none; align-items: center; justify-content: center; width: 24px; height: 22px; color: var(--danger); }
  footer { display: flex; flex-direction: column; gap: 10px; padding: 12px 18px 14px; border-top: 1px solid var(--line); }
  .steer label { display: block; margin-bottom: 6px; color: var(--muted); font-size: 12.5px; font-weight: 500; }
  .row { display: flex; align-items: flex-end; gap: 8px; }
  textarea { flex: 1; min-width: 0; resize: none; field-sizing: content; min-height: 32px; max-height: 160px; padding: 6px 10px; border: 1px solid var(--firm); border-radius: 6px;
    background: var(--bg); color: var(--text); font: inherit; font-size: 13.5px; line-height: 1.4; }
  textarea::placeholder { color: var(--muted); }
  textarea:focus-visible { outline: 2px solid var(--focus); outline-offset: -1px; }
  .row .btn { height: 32px; min-width: 72px; }
  .help { margin-top: 6px; min-height: 16px; color: var(--muted); font-size: 12px; }
  .sent { white-space: pre-wrap; overflow-wrap: anywhere; }
  .problem { color: var(--danger); font-size: 12.5px; }
  .stop { align-self: flex-start; gap: 6px; }
  .stop :global(svg) { fill: currentColor; }
  @media (hover: none) { .keys { display: none; } textarea, .row .btn { min-height: 40px; } }
</style>

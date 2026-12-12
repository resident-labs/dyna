<script lang="ts">
  import { onMount, untrack } from "svelte";
  import { APIError, call } from "../client.ts";
  import type { TranscriptItem, TranscriptPart, Workflow2Node, Workflow2NodeResponse, Workflow2Run } from "../contract.gen.ts";
  import { attemptFailedNote, compactionNote, deriveTimelineGroups, timelineItemRunning, workingLine } from "../timeline.ts";
  import { formatTime } from "../feed.ts";
  import { conversationMedia, readMedia } from "../media.ts";
  import { titleOf } from "../steps.ts";
  import { agentConversation, execResult, live, nodeWords, resultOf, span, tokenDetail, tokens } from "./workflow.ts";
  import AgentRead from "../ui/AgentRead.svelte";
  import Icon from "../ui/Icon.svelte";
  import Markdown from "../ui/Markdown.svelte";
  import PostData from "../ui/PostData.svelte";
  import StatusPill from "../ui/StatusPill.svelte";
  import CollapsibleBody from "../ui/CollapsibleBody.svelte";
  import Composer from "../ui/Composer.svelte";
  import MediaViewer from "../ui/MediaViewer.svelte";
  import ThreadViewport from "../ui/ThreadViewport.svelte";
  import ThreadWork from "../ui/ThreadWork.svelte";

  // A node's drawer over the graph: who it is and how it stands, what it was asked, its live transcript (the thread's own rows, read
  // by its agent's ID as the advisor's are), and what it returned or why it failed. A command shows its command and output. At the
  // foot, a running agent takes steering and can be stopped; a named agent that waits reads steering at its next turn.
  let { run, node, now, operate, onclose }: { run: Workflow2Run; node: Workflow2Node; now: number; operate: boolean; onclose: () => void } = $props();

  const source = $derived({ key: node.key, from: { kind: "session" as const, session: run.session }, at: node.started ?? run.started });
  let detail = $state<Workflow2NodeResponse>();
  let detailFailed = $state(false);
  // A fresh drawer per node. Progress events update the header, not the prompt. Don't let a slow
  // first read overwrite the final result if the agent finishes while the drawer opens.
  // Watch the scalar fields, not the node object replaced on each progress event.
  let nodeState = $derived(node.state);
  let agent = $derived(node.agent);
  let retry = $state(0);
  $effect(() => {
    void nodeState; void retry;
    let current = true;
    detailFailed = false;
    call("workflow.node", untrack(() => ({ run: node.run, key: node.key }))).then(answer => { if (current) detail = answer; }, () => { if (current) detailFailed = true; });
    return () => { current = false; };
  });
  let exec = $derived(node.kind === "exec");
  let output = $derived(exec ? execResult(detail?.result) : undefined);
  let result = $derived(!exec && node.state === "done" ? resultOf(detail?.result) : undefined);
  let reply = $derived(result && "text" in result ? result.text : node.state === "failed" ? detail?.rawText : undefined);
  let running = $derived(node.state === "running");
  let time = $derived(node.state === "queued" ? "" : span(node.started, node.ended, now));
  // A running agent takes steering now; a named one of a live run that waits or is queued reads it at its next turn.
  let steerable = $derived(operate && node.kind === "agent" && live(run) && (running || !!node.name));
  let stoppable = $derived(operate && (running || node.state === "queued"));

  let text = $state("");
  let busy = $state(false);
  let sent = $state<{ text: string; queued: boolean }>();
  let atBottom = $state(true);
  let problem = $state("");
  async function steer() {
    const message = text.trim(), queued = !running;
    if (!message || busy || !steerable) return;
    busy = true; problem = "";
    try {
      await call("workflow.steer", { run: run.run, node: running ? node.key : node.name, text: message });
      text = ""; sent = { text: message, queued }; atBottom = true;
    } catch (error) { problem = error instanceof APIError ? error.detail.message : "Your message did not reach the engine. Try again."; }
    finally { busy = false; }
  }
  let stopping = $state(false);
  async function stop() {
    stopping = true; problem = "";
    await call("workflow.stop", { run: run.run, node: node.key }).catch((error: unknown) => { problem = error instanceof APIError ? error.detail.message : "The stop did not reach the engine. Try again."; });
    stopping = false;
  }
  $effect(() => { if (!running && node.state !== "queued") stopping = false; });

  let close: HTMLButtonElement;
  onMount(() => close.focus({ focusVisible: false } as FocusOptions));
  let mediaIndex = $state<number>();
  let loadFailed = $state<Record<string, boolean>>({});
</script>

{#snippet said(item: TranscriptItem, chunks: Record<string, string>, load: (item: TranscriptItem, part: TranscriptPart) => Promise<void>)}
  <Markdown rhythm="thread" {source} text={chunks[item.id + "/text"] ?? item.text ?? ""} />
  {#if item.more && chunks[item.id + "/text"] === undefined}
    <button class="more" onclick={() => void load(item, "text").catch(() => { loadFailed[item.id] = true; })}>{loadFailed[item.id] ? "Text did not load. Try again" : "Show all"}</button>
  {/if}
{/snippet}

{#snippet failure()}
  {#if node.state === "failed" && node.reason}<div class="failure" role="status"><span class="slot"><Icon name="warning" size={16} /></span><p>{node.reason[0].toUpperCase() + node.reason.slice(1)}</p></div>
  {:else if node.state === "stopped"}<p class="muted">{node.reason || "Stopped."}</p>{/if}
{/snippet}

<aside class="drawer" class:exec aria-label={`${node.label}`}>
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
    <button type="button" bind:this={close} class="close" aria-label="Close" title="Close" onclick={onclose}><Icon name="close" size={16} /></button>
  </header>

  {#if detailFailed}<button class="more" onclick={() => retry++}>Details did not load. Try again</button>{/if}
  {#if exec}
    <div class="body">
      {@render failure()}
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
    </div>
  {:else}
    <ThreadViewport bind:atBottom>
      {#key agent}
        <AgentRead session={run.session} id={agent} {running} workflow>
          {#snippet children(turn, chunks, load)}
            {@const items = turn?.items ?? []}
            {@const { prompt, messages, fallback } = agentConversation(items, reply)}
            {@const groups = deriveTimelineGroups(messages)}
            {#if prompt || detail?.detail}
              <div class="bubble prompt">
                <div class="who">Prompt</div>
                <CollapsibleBody>{#if prompt}{@render said(prompt, chunks, load)}{:else}<Markdown rhythm="thread" {source} text={detail?.detail ?? ""} />{/if}</CollapsibleBody>
              </div>
            {/if}
            {@const media = conversationMedia(items.flatMap(item => item.image ? [readMedia(run.session, item.turn, item.at, titleOf(item).full, item.image)] : []))}
            {#each groups as group, i (group.id)}
              {#if group.kind === "work"}
                <ThreadWork fold={!running || i < groups.length - 1} items={group.items} ended={!running} started={turn!.started} {now} {chunks} onload={load} onopen={() => {}} session={run.session} onmedia={key => { mediaIndex = media.findIndex(entry => entry.key === key); }} />
              {:else if group.kind === "posts"}
                {#each group.item.posts ?? [] as post (post.id)}<div><div class="who">Posted to parent</div>{@render said(post, chunks, load)}</div>{/each}
              {:else if group.item.kind === "steer"}
                <div class="bubble"><div class="who">Input <time datetime={group.item.at}>{formatTime(group.item.at)}</time></div>{@render said(group.item, chunks, load)}</div>
              {:else if group.item.kind === "text" || group.item.kind === "post"}
                <div>{#if group.item.kind === "post"}<div class="who">Posted to parent</div>{/if}{@render said(group.item, chunks, load)}</div>
              {:else if group.item.kind === "attempt_failed"}<p class="muted">{attemptFailedNote(group.item)}</p>
              {:else if group.item.kind === "compaction"}<p class="muted">{compactionNote(group.item)}</p>
              {:else if group.item.kind === "too_large"}<p class="muted">This item is too large to show.</p>{/if}
            {/each}
            {#if mediaIndex !== undefined && media[mediaIndex]}<MediaViewer items={media} initial={mediaIndex} name={() => node.label} root={() => false} room={run.room} loadVisual={async () => []} onclose={() => mediaIndex = undefined} />{/if}
            {#if fallback}<Markdown rhythm="thread" {source} text={fallback} />{/if}
            {#if result && "json" in result}<section><h3>Result</h3><PostData value={result.json} /></section>{/if}
            {@render failure()}
            {@const receipt = sent}
            {#if receipt && !items.some(item => item.kind === "steer" && (item.text === receipt.text || item.text?.includes(`Your parent adds: ${receipt.text}`)))}
              <div class="bubble" role="status"><div class="who">{receipt.queued ? "Queued for next turn" : "Sent"}</div><Markdown rhythm="thread" {source} text={receipt.text} /></div>
            {/if}
            {#if node.state === "queued"}<p class="muted">Waiting for a free agent slot.</p>
            {:else if running && !items.some(item => timelineItemRunning(item, false))}<p class="muted">{node.started ? workingLine(node.started, now) : "Working…"}</p>
            {:else if !running && !messages.length && !result && !reply && !node.reason}<p class="muted">No messages recorded.</p>{/if}
          {/snippet}
        </AgentRead>
      {/key}
    </ThreadViewport>
  {/if}

  {#if problem}<p class="problem" role="alert">{problem}</p>{/if}
  {#if steerable}
    <Composer bind:value={text} thread sending={busy} onsend={steer} placeholder={running ? "Steer this agent" : `Message ${node.name} for its next turn`}
      stop={stoppable ? { label: running ? "Stop this agent" : "Cancel this agent", stopping, failed: false, run: stop } : undefined} />
  {:else if stoppable}
    <footer><button type="button" class="btn stop" disabled={stopping} onclick={stop}><Icon name="stop" size={14} />{stopping ? "Stopping…" : running ? "Stop" : "Cancel"}</button></footer>
  {/if}
</aside>

<style>
  /* A side panel over the graph (design-taste: raised surface, 16 px for floating windows); full screen on a phone. */
  .drawer { position: absolute; top: 12px; right: 12px; bottom: 12px; z-index: 3; display: flex; flex-direction: column; width: min(560px, calc(100% - 24px)); min-height: 0;
    background: var(--bg); border: 1px solid var(--line); border-radius: 16px; box-shadow: 0 12px 32px var(--shadow-lg); overflow: hidden; }
  @media (max-width: 640px) { .drawer { inset: 0; width: auto; border: 0; border-radius: 0; } }
  .drawer.exec, header { background: var(--raised); }
  header { display: flex; align-items: flex-start; gap: 8px; padding: 14px 12px 12px 18px; border-bottom: 1px solid var(--line); }
  .title { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 4px; }
  h2 { margin: 0; font-size: 16px; font-weight: 600; line-height: 1.35; overflow-wrap: anywhere; display: -webkit-box; -webkit-box-orient: vertical; -webkit-line-clamp: 3; line-clamp: 3; overflow: hidden; }
  h2.mono { font-family: var(--mono); font-size: 14px; }
  .facts { display: flex; flex-wrap: wrap; align-items: center; gap: 2px 12px; margin: 0; color: var(--muted); font-size: 12.5px; font-variant-numeric: tabular-nums; }
  .facts span { overflow-wrap: anywhere; }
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
  .bubble { align-self: flex-end; max-width: 86%; min-width: 0; padding: 12px 16px; background: var(--raised); border-radius: 12px; }
  .prompt { align-self: flex-start; }
  .who { display: flex; align-items: baseline; gap: 8px; margin-bottom: 4px; font-size: 14px; font-weight: 600; }
  time { color: var(--muted); font-size: 12.5px; font-weight: 400; }
  .more { align-self: center; padding: 4px; border: 0; background: none; color: var(--muted); font: inherit; font-size: 13px; cursor: pointer; }
  .more:hover { color: var(--text); }
  .more:focus-visible { outline: 2px solid var(--focus); }
  .failure { display: flex; gap: 6px; font-size: 14px; line-height: 22px; }
  .failure p { white-space: pre-wrap; line-height: 22px; }
  .slot { display: inline-flex; flex: none; align-items: center; justify-content: center; width: 24px; height: 22px; color: var(--danger); }
  footer { display: flex; flex-direction: column; gap: 10px; padding: 12px 18px 14px; border-top: 1px solid var(--line); }
  .problem { margin: 0 18px 8px; color: var(--danger); font-size: 13.5px; }
  .stop { align-self: flex-start; gap: 6px; }
  .stop :global(svg) { fill: currentColor; }
  @media (max-width: 640px) { .bubble { max-width: 94%; } }
</style>

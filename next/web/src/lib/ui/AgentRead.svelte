<script lang="ts">
  import { onDestroy, untrack, type Snippet } from "svelte";
  import { call } from "../client.ts";
  import type { TranscriptItem, TranscriptPart, TranscriptReadResponse, TranscriptTurn } from "../contract.gen.ts";
  import { watchTranscripts } from "../stream.ts";
  import { mergeTimelineItems } from "../timeline.ts";
  import { transcriptReader } from "../transcript-reader.ts";

  // One turn of an in-box agent. A workflow agent's turn is its own; an advisor's belongs to the session.
  let { session, id, running, workflow = false, oncount, children }: {
    session: string; id?: string; running: boolean; workflow?: boolean; oncount?: (steps: number) => void;
    children: Snippet<[turn: TranscriptTurn | undefined, chunks: Record<string, string>, load: (item: TranscriptItem, part: TranscriptPart) => Promise<void>]>;
  } = $props();
  let turn = $state<TranscriptTurn>();
  let chunks: Record<string, string> = $state({});
  let failed = $state(false), earlier = $state(false), paging = $state(false), pageFailed = $state(false);
  let reading = false, again = false, closed = false;
  onDestroy(() => { closed = true; });
  const fetchPage = transcriptReader(() => !closed);
  async function read() {
    if (reading) { again = true; return; }
    reading = true;
    try {
      const page = await fetchPage({ session, agent: id });
      const latest = page?.turns?.[0];
      if (latest && turn && workflow) latest.items = mergeTimelineItems(turn.items ?? [], latest.items ?? []);
      turn = latest;
      oncount?.(turn?.items?.filter(item => item.kind === "tool").length ?? 0);
      failed = false;
    } catch { failed = true; }
    finally { reading = false; if (again && !closed) { again = false; void read(); } }
  }
  // The first read is a bounded tail. Only read the older pages on request, not on every live update.
  async function more() {
    if (!turn) return;
    paging = true; pageFailed = false;
    try {
      let cursor = 0;
      for (;;) {
        const page = await fetchPage({ session, agent: id, turn: turn.id, page: "older_items", cursor });
        const next = page?.turns?.[0];
        if (!next || !turn) return;
        turn.items = mergeTimelineItems(next.items ?? [], turn.items ?? []);
        if (!next.olderItems) break;
        if (!next.nextItem || next.nextItem <= cursor) throw new Error("Transcript cursor did not advance");
        cursor = next.nextItem;
      }
      earlier = true;
    } catch { pageFailed = true; }
    finally { paging = false; }
  }
  async function load(item: TranscriptItem, part: TranscriptPart) {
    if (!turn) return;
    let offset: number | undefined = 0, value = "";
    do {
      const page: TranscriptReadResponse = await call("transcript.read", { session, agent: id, turn: turn.id, item: item.id, part, offset });
      value += page.chunk ?? "";
      offset = page.nextOffset;
    } while (offset !== undefined && !closed);
    chunks[item.id + "/" + part] = value;
  }
  // The session can run several agents at once. Only a change to this turn (or a reconnect) needs a new read.
  $effect(() => {
    if (!id) return;
    untrack(() => void read());
    if (!running) return;
    return watchTranscripts((changed, key) => { if (!changed || (changed === session && (!workflow || key === id))) void read(); });
  });
</script>

{#if workflow && failed}<button onclick={() => void read()}>Conversation did not load. Try again</button>{/if}
{#if workflow && !earlier && (turn?.olderItems || turn?.mandatoryItems)}<button disabled={paging} onclick={() => void more()}>{paging ? "Loading…" : pageFailed ? "Earlier work did not load. Try again" : "Show earlier work"}</button>{/if}
{@render children(turn, chunks, load)}

<style>
  button { align-self: center; border: 0; background: none; color: var(--muted); font: inherit; font-size: 14px; cursor: pointer; }
  button:hover { color: var(--text); }
  button:focus-visible { outline: 2px solid var(--focus); }
</style>

<script lang="ts">
  import { causes } from "../notices.ts";
  import { needsOwner } from "../room.svelte.ts";
  import { onDestroy, onMount, tick, untrack, type Snippet } from "svelte";
  import { call } from "../client.ts";
  import { transcriptReader } from "../transcript-reader.ts";
  import { decodeEvent } from "../event.ts";
  import { hue } from "../identity.ts";
  import { visibleAttachments, boxRow, dayLabel, formatTime, fullTime, waits } from "../feed.ts";
  import BoxRestart from "./BoxRestart.svelte";
  import { watchTranscripts } from "../stream.ts";
  import { sourceLabel } from "../source.ts";
  import type { Attachment, Principal, RoomID, PostRequest, TranscriptInput, TranscriptItem, TranscriptPart, TranscriptTurn, TranscriptPage } from "../contract.gen.ts";
  import type { RoomStore } from "../room.svelte.ts";
  import Icon from "./Icon.svelte";
  import PromptUpdate from "./PromptUpdate.svelte";
  import Avatar from "./Avatar.svelte";
  import CollapsibleBody from "./CollapsibleBody.svelte";
  import Markdown from "./Markdown.svelte";
  import SlowSend from "./SlowSend.svelte";
  import PostData from "./PostData.svelte";
  import PostAttachments from "./PostAttachments.svelte";
  import MediaViewer from "./MediaViewer.svelte";
  import { conversationMedia, readMedia, type MediaItem, type MediaRow } from "../media.ts";
  import { titleOf } from "../steps.ts";
  import TranscriptWorkRow from "./TranscriptWorkRow.svelte";
  import AdvisorAnswer from "./AdvisorAnswer.svelte";
  import TimelineMinimap from "./TimelineMinimap.svelte";
  import PostTarget from "./PostTarget.svelte";
  import QuestionCard from "./QuestionCard.svelte";
  import RequestCard from "./RequestCard.svelte";
  import EngineRestartNotice from "./EngineRestartNotice.svelte";
  import { attemptFailedNote, compactionNote, deriveTimelineGroups, engineEventsNote, finalTimelineItem, foldInputRuns, ownPost, postDestination, mergeTimelineInputs, mergeTimelineItems, timelineTailPosts, steerInput, timelineInput, timelineInputText, timelineItemRunning, timelineSegments, pendingStartBrief, workFoldLabel, workingLine, type TimelineFeed } from "../timeline.ts";

  // With step, the thread reads one worker of a crew: its transcript alone, and nothing that was sent to the crew.
  let { hasRoom, session, step, roomName, store, admin = false, operate, unsent, onunsent, onsettled, onpostlocation, navigate, startingBrief, clock = Date.now }: { hasRoom: (room: RoomID) => boolean; startingBrief?: string; session: string; step?: string; roomName: string; store: RoomStore; admin?: boolean; operate: boolean; unsent: PostRequest[]; onunsent: (request: PostRequest) => void; onsettled: (request: PostRequest) => void; onpostlocation: (room: string, seq: number) => void; navigate: (event: MouseEvent & { currentTarget: HTMLAnchorElement }) => void; clock?: () => number } = $props();
  const view = untrack(() => store.window({ kind: "dm", session }));
  view.onunsent = request => onunsent(request);
  view.onsettled = request => onsettled(request);
  $effect(() => {
    const shown = new Set(untrack(() => [...view.pendingPosts.values()].map(post => post.request)));
    for (const request of unsent) if (!shown.has(request)) view.unsent(request);
  });
  onDestroy(() => store.leave(view));
  // A sent message shows at the end, so the thread goes there with it.
  export async function send(request: PostRequest) { atBottom = true; await view.post(request); }
  // A closed session can have a transcript with no DM events, so the thread is empty only when neither has anything.
  export const empty = () => view.ready && !view.ordered.length && loaded && !turns.length;
  let asking = $derived(step ? [] : store.pendingQuestions(session));
  // What the session waits on the owner to approve: the header says Needs you, so the thread shows what for.
  let requesting = $derived(step ? [] : [...store.requests.values()].filter(request => needsOwner(request) && request.by.session === session));
  // A request decided while the thread is open stays as its one-line record, as in the feed; older ones are in the feed alone.
  const waited = new Set<string>();
  let decided = $derived.by(() => { for (const request of requesting) waited.add(request.id); return [...store.requests.values()].filter(request => request.state !== "pending" && waited.has(request.id)); });
  let turns: TranscriptTurn[] = $state([]);
  let clearedAt: string | undefined = $state();
  let pendingBrief = $derived(pendingStartBrief(startingBrief, turns));
  let expandedWork: Record<string, boolean> = $state({});
  let before: string | undefined = $state();
  let now = $state(clock());
  // An open turn of a closed session or a failed box never ends, so it does not count as running.
  let closed = $derived(store.ready && !store.sessions.has(session));
  let boxFailed = $derived(step || closed ? undefined : store.boxFailures.get(session));
  let stalled = $derived(closed || store.boxFailures.has(session));
  // The store hears turn.ended at once and a transcript read can lag it, so a turn the store no longer runs is over.
  let liveTurn = $derived(store.turns.get(session));
  const running = (turn: TranscriptTurn) => !turn.ended && !stalled && (!store.ready || liveTurn === turn.id);
  // Why a message is still waiting, in the owner's words: the box, the running turn, or nothing yet.
  let box = $derived(store.boxes.get(session));
  let reason = $derived(store.pendingReasons.get(session));
  let queuedNote = $derived(box === "lost" || box === "failed" ? "Queued · its box stopped"
    : liveTurn ? "Queued · it reads this next"
    : box === "pending" && reason ? `Queued · ${waits[reason].toLowerCase()}`
    : box && box !== "ready" ? "Queued · waking the session" : "Queued");
  $effect(() => {
    if (!turns.some(running)) return;
    now = clock();
    const timer = setInterval(() => { now = clock(); }, 1000);
    return () => clearInterval(timer);
  });
  let loading = $state(false), failed = $state(false);
  let pending = false;
  let scroller: HTMLDivElement, content: HTMLDivElement;
  let frameWidth = $state(0), currentTurn = $state<string | null>(null);
  let visibleTurns: string[] = $state([]);
  let minimapTurns = $derived(turns.map(turn => ({ id: turn.id, userText: turn.inputs?.[0] ? timelineInputText(turn.inputs[0], id => sender("session", id), chunks["input:" + turn.inputs[0].id + "/text"]) : null, assistantText: finalTimelineItem(turn.items ?? [], session)?.text ?? null, visible: visibleTurns.includes(turn.id) })));
  let positionFrame = 0;
  function updatePosition() {
    if (positionFrame) return;
    positionFrame = requestAnimationFrame(() => {
    positionFrame = 0;
    const bounds = scroller.getBoundingClientRect();
    const visible = [...scroller.querySelectorAll<HTMLElement>("article[data-turn]")].filter(el => { const rect = el.getBoundingClientRect(); return rect.bottom > bounds.top && rect.top < bounds.bottom; });
    visibleTurns = visible.flatMap(el => el.dataset.turn ? [el.dataset.turn] : []);
    currentTurn = visibleTurns[0] ?? null;
    });
  }
  let atBottom = $state(true);
  let lastTop = 0, clicked = -Infinity;
  const gap = () => scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight;
  // Scrolling up leaves the end at once, so new content never pulls the owner back; coming near it again follows it.
  // Only a move up leaves it: a scroll event reports the thread's own move to the end a frame late, and what was added
  // in that frame (a sent message and its Working line are over 80 px) is a gap the owner did not make.
  function scrolled() {
    if (scroller.scrollTop < lastTop) atBottom = gap() < 2;
    else if (gap() < 80) atBottom = true;
    lastTop = scroller.scrollTop;
    updatePosition();
    if (loaded && before && !loading && scroller.scrollTop < 100) void load(true);
  }
  // The thread stays at its end as it grows or the composer resizes. A fold the owner opens stays where it was clicked.
  function resized() {
    if (atBottom && performance.now() - clicked > 200) scroller.scrollTop = scroller.scrollHeight;
    else if (atBottom) atBottom = gap() < 80;
    updatePosition();
  }
  let loaded = $state(false);
  let destroyed = false;
  const readTranscript = transcriptReader(() => !destroyed);
  let tailPosts = $derived(step ? [] : timelineTailPosts(view.posts(), loaded ? turns : failed ? null : undefined, liveTurn));
  let pendingPosts = $derived(step ? [] : [...view.pendingPosts.values()]);
  // The owner's words a failed last turn read, so one press sends them again; only while nothing newer waits.
  let resendable = $derived(!operate || step || closed || tailPosts.length || pendingPosts.length || turns.at(-1)?.outcome !== "failed" ? []
    : (turns.at(-1)?.inputs ?? []).filter(input => input.from.kind === "owner" && timelineInput(input, id => sender("session", id)).kind === "message"));
  // A long message arrives cut, so its whole text loads first; if it cannot, nothing is sent and the text's own Try again shows.
  let resending = $state(false);
  async function resend() {
    const turn = turns.at(-1)!, inputs = resendable;
    resending = true;
    const loaded = await Promise.all(inputs.map(input => !input.more || chunks["input:" + input.id + "/text"] !== undefined || fetchPart(turn.id, "input:" + input.id, "text")));
    resending = false;
    if (loaded.every(Boolean)) for (const input of inputs) void send({ room: store.room, home: { kind: "dm", session }, text: timelineInput(input, id => sender("session", id), chunks["input:" + input.id + "/text"]).text, attachments: input.attachments?.length ? input.attachments : undefined });
  }
  let quiet = $derived(!turns.length && !tailPosts.length && !pendingPosts.length && !pendingBrief && !asking.length && !requesting.length && !clearedAt);
  // The first message after a turn may start a new day. It waits outside any turn, so its day mark is here too.
  let waitingSince = $derived(tailPosts[0]?.post.at ?? pendingPosts[0]?.at);

  async function load(older = false) {
    if (loading) { if (!older) pending = true; return; }
    loading = true;
    try {
      const page = await call("transcript.read", { session, step, before: older ? before : undefined });
      if (destroyed) return;
      const incoming = page.turns ?? [];
      if (older) {
        // Measured from the end, so this holds with or without the browser's own scroll anchoring.
        const end = scroller.scrollHeight - scroller.scrollTop;
        turns = [...incoming.reverse(), ...turns];
        before = page.before;
        await tick();
        scroller.scrollTop = scroller.scrollHeight - end;
      } else {
        const ids = new Set(incoming.map(turn => turn.id));
        const overlaps = turns.some(turn => ids.has(turn.id));
        const retained = overlaps ? turns.filter(turn => !ids.has(turn.id)) : [];
        const old = new Map(turns.map(turn => [turn.id, turn]));
        turns = [...retained, ...incoming.reverse().map(turn => {
          const previous = old.get(turn.id);
          return previous ? { ...turn, inputs: mergeTimelineInputs(previous.inputs ?? [], turn.inputs ?? []), items: mergeTimelineItems(previous.items ?? [], turn.items ?? []), olderItems: previous.olderItems || turn.olderItems, nextItem: previous.olderItems ? previous.nextItem : turn.nextItem,
            ...(paging.has(turn.id + "/inputs") ? { after: previous.after } : {}),
            ...(paging.has(turn.id + "/items") ? { mandatoryItems: previous.mandatoryItems, nextMandatory: previous.nextMandatory } : {}),
            ...(paging.has(turn.id + "/posts") ? { mandatoryPosts: previous.mandatoryPosts, nextMandatoryPost: previous.nextMandatoryPost } : {}),
            ...(paging.has(turn.id + "/older") ? { olderItems: previous.olderItems, nextItem: previous.nextItem } : {}) } : turn;
        })];
        if (!retained.length) before = page.before;
        clearedAt = page.clearedAt ?? undefined;
      }
      failed = false;
      loaded = true;
    } catch { failed = true; }
    finally {
      loading = false;
      if (pending && !destroyed) { pending = false; void load(); }
      else if (!failed && !destroyed && before) {
        await tick();
        if (!destroyed && !loading && scroller.scrollHeight <= scroller.clientHeight) void load(true);
      }
    }
  }
  function markRead() {
    if (loaded && atBottom && view.ready && view.atPresent && document.visibilityState === "visible") store.see({ kind: "dm", session }, view.newest);
  }
  // view.newest is a plain read, so the effect also follows the events themselves: what arrives while the owner watches is read.
  $effect(() => { void view.ordered.length; markRead(); });
  // Reload transcript when this session's conversation is cleared while the DM is open.
  let seenCleared = untrack(() => step ? undefined : store.cleared.get(session));
  $effect(() => {
    const at = step ? undefined : store.cleared.get(session);
    if (at && at !== seenCleared) {
      seenCleared = at;
      if (untrack(() => loaded)) void load();
    }
  });
  onMount(() => {
    document.addEventListener("visibilitychange", markRead);
    const stop = watchTranscripts(id => { if (!id || id === session) void load(); });
    const sizes = new ResizeObserver(resized);
    sizes.observe(scroller);
    sizes.observe(content);
    void load();
    return () => { destroyed = true; cancelAnimationFrame(positionFrame); stop(); sizes.disconnect(); document.removeEventListener("visibilitychange", markRead); };
  });
  const paging = new Set<string>();
  type PageKind = "items" | "posts" | "older";
  const pageCursors: Record<PageKind, { page: TranscriptPage; cursor: (turn: TranscriptTurn) => number; more: (turn: TranscriptTurn) => boolean; patch: (turn: TranscriptTurn) => Partial<TranscriptTurn> }> = {
    items: { page: "mandatory_items", cursor: turn => turn.nextMandatory ?? 0, more: turn => !!turn.mandatoryItems, patch: turn => ({ mandatoryItems: turn.mandatoryItems, nextMandatory: turn.nextMandatory }) },
    posts: { page: "mandatory_posts", cursor: turn => turn.nextMandatoryPost ?? 0, more: turn => !!turn.mandatoryPosts, patch: turn => ({ mandatoryPosts: turn.mandatoryPosts, nextMandatoryPost: turn.nextMandatoryPost }) },
    older: { page: "older_items", cursor: turn => turn.nextItem ?? 0, more: turn => !!turn.olderItems, patch: turn => ({ olderItems: turn.olderItems, nextItem: turn.nextItem }) },
  };
  function readContinuation(turn: TranscriptTurn, kind: PageKind) {
    const key = turn.id + "/" + kind;
    if (paging.has(key)) return;
    paging.add(key);
    const pageKind = pageCursors[kind];
    void (async () => {
      let cursor = pageKind.cursor(turn);
      for (;;) {
        const page = await readTranscript({ session, step, turn: turn.id, page: pageKind.page, cursor });
        if (!page) return;
        const next = page.turns?.[0];
        if (!next) throw new Error("Missing transcript page");
        turns = turns.map(item => item.id === turn.id ? { ...item, items: mergeTimelineItems(item.items ?? [], next.items ?? []), ...pageKind.patch(next) } : item);
        if (!pageKind.more(next)) break;
        const nextCursor = pageKind.cursor(next);
        if (nextCursor === cursor) throw new Error("Transcript cursor did not advance");
        cursor = nextCursor;
      }
    })().catch(() => { failed = true; }).finally(() => { paging.delete(key); });
  }
  function readInputs(turn: TranscriptTurn) {
    const key = turn.id + "/inputs";
    if (paging.has(key)) return;
    paging.add(key);
    void (async () => {
      let after = turn.after;
      while (after) {
        const page = await readTranscript({ session, step, turn: turn.id, afterItem: after });
        if (!page) return;
        const next = page.turns?.[0];
        if (!next || next.after === after) throw new Error("Transcript input cursor did not advance");
        turns = turns.map(item => item.id === turn.id ? { ...item, ...next, after: next.after, inputs: mergeTimelineInputs(item.inputs ?? [], next.inputs ?? []), items: mergeTimelineItems(item.items ?? [], next.items ?? []),
          ...(paging.has(turn.id + "/items") ? pageCursors.items.patch(item) : {}),
          ...(paging.has(turn.id + "/posts") ? pageCursors.posts.patch(item) : {}),
          ...(paging.has(turn.id + "/older") ? pageCursors.older.patch(item) : {}) } : item);
        after = next.after;
      }
    })().catch(() => { failed = true; }).finally(() => { paging.delete(key); });
  }
  // Dyna: Mandatory overflow pages load immediately; older tool pages load on disclosure.
  $effect(() => {
    for (const turn of turns) {
      if (turn.after) void readInputs(turn);
      if (turn.mandatoryItems) void readContinuation(turn, "items");
      if (turn.mandatoryPosts) void readContinuation(turn, "posts");
    }
  });
  let chunks: Record<string, string> = $state({});
  let chunkFailed: Record<string, boolean> = $state({});
  const fetching = new Map<string, Promise<boolean>>();
  // Reports whether the part loaded. A caller that arrives during a read shares its result.
  function fetchPart(turn: string, item: string, part: TranscriptPart): Promise<boolean> {
    const key = item + "/" + part;
    const running = fetching.get(key);
    if (running) return running;
    const read = (async () => {
      let offset: number | undefined = 0, value = "";
      try {
        do {
          const page = await readTranscript({ session, step, turn, item, part, offset });
          if (!page) return false;
          value += page.chunk ?? "";
          offset = page.nextOffset;
        } while (offset !== undefined);
        chunks[key] = value;
        chunkFailed[key] = false;
        return true;
      } catch { chunkFailed[key] = true; return false; }
      finally { fetching.delete(key); }
    })();
    fetching.set(key, read);
    return read;
  }
  // Dyna: Text can exceed the page budget; load its full content without a disclosure.
  $effect(() => {
    for (const turn of turns) {
      // A folded run of engine events shows no text, so only the inputs shown as rows load whole.
      for (const { input } of foldInputRuns(turn.inputs ?? []).filter(run => run.kind === "input")) {
        const key = "input:" + input.id + "/text";
        if (input.more && chunks[key] === undefined && !chunkFailed[key]) void fetchPart(turn.id, "input:" + input.id, "text");
      }
      for (const item of turn.items ?? []) {
        const messages = item.kind === "text" || item.kind === "post" || item.kind === "steer" ? [item] : item.posts ?? [];
        for (const message of messages) {
          const key = message.id + "/text";
          if (message.more && chunks[key] === undefined && !chunkFailed[key]) void fetchPart(turn.id, message.id, "text");
        }
      }
    }
  });
  let mediaRows: MediaRow[] = $derived(turns.flatMap(turn => [
    ...(turn.inputs ?? []).map(input => ({ key: input.id, event: input.id, room: input.room, from: input.from, at: input.at, attachments: input.attachments ?? [] })),
    ...(turn.items ?? []).flatMap(item => item.image ? [readMedia(session, turn.id, item.at, titleOf(item).full, item.image)] : []),
    ...(turn.items ?? []).flatMap(item => [item, ...(item.posts ?? [])]).map(item => ({ key: item.id, event: item.event ?? item.id, room: item.room ?? store.room, from: item.from ?? { kind: "engine" as const }, at: item.at, attachments: item.attachments ?? [] })),
  ]).concat(tailPosts.map(({ post }) => ({ key: post.id, event: post.id, room: post.room ?? store.room, from: post.from, at: post.at, attachments: post.body.attachments ?? [] })))
    .concat(pendingPosts.map(post => ({ key: pendingKey(post.id), event: pendingKey(post.id), room: store.room, from: { kind: "owner" as const }, at: post.at, attachments: post.request.attachments ?? [] }))));
  let media = $derived(conversationMedia([...mediaRows].sort((a, b) => a.at.localeCompare(b.at))));
  let mediaIndex: number | undefined = $state();
  function openMedia(key: string, position: number) { const index = media.findIndex(item => item.key === key && item.position === position); if (index >= 0) mediaIndex = index; }
  const mediaName = (id: string) => store.names.get(id) ?? "Session";
  const mediaRoot = (id?: string) => { const entry = id ? store.sessions.get(id) : undefined; return !!entry && !entry.parent; };
  let newest = $derived(new Map(turns.flatMap(turn => (turn.items ?? []).flatMap(item => [item, ...(item.posts ?? [])]).flatMap(item => (item.attachments ?? []).flatMap(file => file.visual ? [[file.visual.id, file.visual] as const] : [])))));
  async function loadVisual(item: MediaItem) {
    const matches = media.filter(entry => entry.file.visual?.id === item.file.visual?.id && entry.event);
    const versions = await Promise.all(matches.map(async entry => {
      const page = await call("events.list", { room: entry.room ?? store.room, event: entry.event, afterSeq: 0, limit: 1 });
      const event = page.events?.[0] && decodeEvent(page.events[0]);
      return event?.type === "post.created" && event.id === entry.event && entry.file.visual ? { event, visual: entry.file.visual } : undefined;
    }));
    return versions.filter(entry => entry !== undefined).reverse();
  }
  const sender = (kind: string, id?: string) => kind === "owner" ? "you" : id ? store.names.get(id) ?? "Session" : "Dyna";
  const sameDay = (a: string, b: string) => new Date(a).toDateString() === new Date(b).toDateString();
  const pendingKey = (id: number) => `pending:${id}`;
  export function jumpMedia(key: string) {
    scroller.querySelector<HTMLElement>(`[data-media-key="${CSS.escape(key)}"]`)?.scrollIntoView({ block: "center" });
  }
</script>

{#snippet message(key: string, text: string, attachments: Attachment[] | null | undefined, event?: string, at?: string, data?: import("../contract.gen.ts").JSONData, dataRef?: import("../contract.gen.ts").PostDataRef | null, dataAttachment?: number | null, from: Principal = { kind: "session", session })}
  <Markdown rhythm="thread" {text} source={{ key, from, at: at ?? "" }} />
  {#if data !== undefined || dataRef}{#key dataRef?.file.sha256}<PostData value={data} reference={dataRef} />{/key}{/if}
  {@const shownAttachments = visibleAttachments(attachments ?? [],dataAttachment)}
  {#if shownAttachments.length}<PostAttachments onmedia={position => openMedia(key, shownAttachments[position].position)} attachments={shownAttachments.map(({file})=>file)} {newest} {event} {at} />{/if}
{/snippet}

{#snippet textRetry(turn: TranscriptTurn, item: string)}
  {#if chunkFailed[item + "/text"]}<button class="retry" onclick={() => void fetchPart(turn.id, item, "text")}>Text did not load. Try again</button>{/if}
{/snippet}

<!-- One layout from send to delivered: the states show around the bubble and never move it. -->
{#snippet ownerMessage(key: string, at: string | undefined, sending: boolean, body: Snippet, note?: Snippet)}
  <div class="owner-message" data-media-key={key}>
    <div class="bubble" class:sending title={at && formatTime(at)}>{@render body()}</div>
    {@render note?.()}
  </div>
{/snippet}

<!-- Another speaker mirrors the owner's bubble from the left. Attachments stay in view, so a message with them never folds. -->
{#snippet inbound(key: string, from: Principal, at: string, body: Snippet, whole: boolean, source?: TranscriptInput["source"])}
  {@const linked = !source || hasRoom(source.room)}
  {@const name = source ? sourceLabel(source) : sender(from.kind, from.session)}
  <div class="agent-input" data-media-key={key}>
    <div class="agent-sender"><Avatar kind={from.kind} {name} size={20} />{#if from.session && linked}<a href={`/r/${encodeURIComponent(source?.room ?? store.room)}/s/${encodeURIComponent(from.session)}`} onclick={navigate} style:--hue={hue(name)}>{name}</a>{:else}<strong class={from.kind} style:--hue={hue(name)}>{name}</strong>{/if}<time datetime={at}>{formatTime(at)}</time></div>
    {#if whole}{@render body()}{:else}<CollapsibleBody>{@render body()}</CollapsibleBody>{/if}
  </div>
{/snippet}

<!-- An outside feed message is framed with a dashed left rule and faint tint so it reads as external text, not an owner or session post. -->
{#snippet feedMessage(key: string, feed: TimelineFeed, text: string, at: string, turn: TranscriptTurn, part: string)}
  <div class="feed-input" data-media-key={key} aria-label={feed.author ? `Outside feed message from ${feed.author} via ${feed.service}` : `Outside feed message via ${feed.service}`}>
    <div class="feed-sender">
      <span class="feed-icon" aria-hidden="true"><Icon name="inbox" size={14} /></span>
      <strong class="feed-service">{feed.service}</strong>
      <span class="feed-tag" title="Outside text from a feed">feed</span>
      {#if feed.author}<span class="feed-author">{feed.author}</span>{/if}
      <time datetime={at} title={fullTime(at)}>{formatTime(at)}</time>
    </div>
    <CollapsibleBody>
      {#if text}<Markdown rhythm="thread" {text} mentions={false} />{/if}
      {#if feed.data !== undefined}<PostData value={feed.data} />{/if}
      {@render textRetry(turn, part)}
    </CollapsibleBody>
  </div>
{/snippet}

{#snippet postItem(turn: TranscriptTurn, item: TranscriptItem)}
  {#if item.kind === "post" && item.type === "service.sent"}
    <div class="agent-message sent service-sent" data-media-key={item.id}>
      <div class="service-sent-head">
        {#if item.to}<span class="service-sent-to">→ {item.to}</span>{#if item.service}<span class="service-sent-sep" aria-hidden="true">·</span><span class="service-sent-via">{item.service}</span>{/if}{:else if item.service}<span class="service-sent-to">→ {item.service}</span>{/if}{#if item.to || item.service}<span class="service-sent-sep" aria-hidden="true">·</span>{/if}<time datetime={item.at} title={fullTime(item.at)}>{formatTime(item.at)}</time>
      </div>
      <CollapsibleBody>
        <Markdown rhythm="thread" text={chunks[item.id + "/text"] ?? item.text ?? ""} source={{ key: item.id, from: item.from ?? { kind: "session", session }, at: item.at }} />
        {@render textRetry(turn, item.id)}
      </CollapsibleBody>
    </div>
  {:else}
    {@const to = item.kind === "post" ? postDestination(item, session, store.room, roomName, id => sender("session", id)) : undefined}
    {#snippet destination()}<div class="post-destination"><PostTarget to={to!} onjump={item.room && item.seq ? () => onpostlocation(item.room!, item.seq!) : undefined} /></div>{/snippet}
    {#snippet content()}
      {@render message(item.id, chunks[item.id + "/text"] ?? item.text ?? "", item.attachments, item.event ?? item.id, item.at, item.data, item.dataRef, item.dataAttachment, item.from ?? { kind: "session", session })}
      {@render textRetry(turn, item.id)}
    {/snippet}
    {#snippet body()}{#if to}{@render destination()}{/if}{@render content()}{/snippet}
    {#if item.kind === "post" && !ownPost(item, session)}{@render inbound(item.id, item.from ?? { kind: "engine" }, item.at, body, !!item.attachments?.length)}
    <!-- A post to somewhere else is the session's own writing, so it reads whole like its replies; a rule and its destination mark where it went. -->
    {:else}<div class="agent-message" class:sent={!!to} data-media-key={item.id}>{@render body()}</div>{/if}
  {/if}
{/snippet}

<!-- What a session read, at the start of a turn or as a steer. Part names the item whose full text loads for it. -->
{#snippet inputRow(turn: TranscriptTurn, key: string, part: string, input: TranscriptInput)}
  {@const shown = timelineInput(input, id => sender("session", id), chunks[part + "/text"])}
  {#snippet body()}
    {@render message(key, shown.text, input.attachments, input.id, input.at, input.data, input.dataRef, input.dataAttachment, input.from)}
    {@render textRetry(turn, part)}
  {/snippet}
  {#if shown.kind === "feed"}
    {@render feedMessage(key, shown.feed, shown.text, input.at, turn, part)}
  {:else if shown.kind !== "message"}
    {#if !(input.type === "service.message" && input.more && chunks[part + "/text"] === undefined && chunkFailed[part + "/text"])}
      <!-- A line about its own sender already names it. -->
      {@const name = input.source ? sourceLabel(input.source) : input.from.session && input.from.session !== shown.session ? sender("session", input.from.session) : undefined}
      <div class="muted turn-note input-line" class:failure={shown.kind === "failed"} title={formatTime(input.at)}>
        <span class="slot"><Icon name={shown.kind === "failed" ? "warning" : "inbox"} size={14} /></span>
        {#if name}<span class="agent-sender">{#if !input.source || hasRoom(input.source.room)}<a href={`/r/${encodeURIComponent(input.source?.room ?? store.room)}/s/${encodeURIComponent(input.from.session ?? "")}`} onclick={navigate} style:--hue={hue(name)}>{name}</a>{:else}<strong class={input.from.kind} style:--hue={hue(name)}>{name}</strong>{/if}</span>{/if}
        <span>{#if shown.restart}<EngineRestartNotice event={shown.restart} />{:else if shown.url}<a href={shown.url} target="_blank" rel="noopener noreferrer">{shown.text}</a>{:else}{shown.text}{/if}</span>
      </div>
    {/if}
    {@render textRetry(turn, part)}
  {:else if input.from.kind === "owner"}{@render ownerMessage(key, input.at, false, body)}
  {:else}{@render inbound(key, input.from, input.at, body, !!input.attachments?.length, input.source)}{/if}
{/snippet}

{#snippet dayMark(at: string, before?: string)}
  {#if !before || !sameDay(before, at)}<p class="day">{dayLabel(at, clock())}</p>{/if}
{/snippet}

{#if mediaIndex !== undefined}<MediaViewer room={store.room} {loadVisual} items={media} initial={mediaIndex} name={mediaName} root={mediaRoot} onclose={() => mediaIndex = undefined} onjump={jumpMedia} />{/if}

<div class="thread-frame" bind:clientWidth={frameWidth}>
{#if frameWidth >= 880 && !step && turns.length > 5}<TimelineMinimap turns={minimapTurns} current={currentTurn} onselect={(id) => scroller.querySelector<HTMLElement>(`article[data-turn="${CSS.escape(id)}"]`)?.scrollIntoView({ block: "start", behavior: "smooth" })} />{/if}
<div class="thread" bind:this={scroller} onscroll={scrolled}>
  <div class="body" bind:this={content} onclickcapture={() => { clicked = performance.now(); }}>
    {#if before && loaded}<div class="skeleton" aria-hidden="true"><i></i></div>{/if}
    {#if !loaded && !failed && !pendingBrief}<div class="skeleton first" aria-hidden="true"><i></i><i></i><i></i></div>{/if}
    {#if pendingBrief}
      {@render dayMark(new Date(now).toISOString())}
      {#snippet brief()}<Markdown rhythm="thread" text={pendingBrief ?? ""} />{/snippet}
      {@render ownerMessage("brief", undefined, false, brief)}
    {/if}
    {#each turns as turn, index (turn.id)}
      {@const segments = timelineSegments(turn.id, turn.items ?? [])}
      {#if turn.clearedAt}<p class="cleared-divider" role="separator"><span>Conversation cleared · <time datetime={turn.clearedAt} title={fullTime(turn.clearedAt)}>{formatTime(turn.clearedAt)}</time></span></p>{/if}
      {@render dayMark(turn.started, turns[index - 1]?.started)}
      <article data-turn={turn.id} class:ended={!running(turn)}>
        {#each foldInputRuns(turn.inputs ?? []) as run (run.kind === "input" ? run.input.id : run.id)}
          {#if run.kind === "input"}{@render inputRow(turn, run.input.id, "input:" + run.input.id, run.input)}
          {:else}<p class="muted turn-note input-line" title={formatTime(run.from)}><span class="slot"><Icon name="inbox" size={14} /></span><span>{engineEventsNote(run)}</span></p>{/if}
        {/each}
        {#each segments as segment, position (segment.id)}
          {#each segment.steers as steer (steer.id)}{@render inputRow(turn, steer.id, steer.id, steerInput(steer))}{/each}
          <!-- Dyna: In a finished turn, each work group collapses in place to its own row so narration stays divided by the work it refers to. -->
          {#if turn.ended && !position && turn.olderItems}
            <button class="work-header" onclick={() => void readContinuation(turn, "older")}>Earlier work<span><Icon name="chevron" size={14} /></span></button>
          {/if}
          {#each deriveTimelineGroups(segment.items) as group (group.id)}
            {#if group.kind === "work"}
              {#if turn.ended}
                <div class="work-fold">
                  <button class="work-header" aria-expanded={!!expandedWork[group.id]} onclick={() => { expandedWork[group.id] = !expandedWork[group.id]; if (expandedWork[group.id] && turn.olderItems) void readContinuation(turn, "older"); }}>{workFoldLabel(group.items)}<span class:open={expandedWork[group.id]}><Icon name="chevron" size={14} /></span></button>
                  {#if expandedWork[group.id]}
                    <TranscriptWorkRow items={group.items} finished={store.finished.get(session)} ended={!running(turn)} started={turn.started} {now} activity={store.activityKinds.get(session)} {chunks} {session} onmedia={key => openMedia(key, 0)}
                      onopen={() => { if (turn.olderItems) void readContinuation(turn, "older"); }}
                      onload={async (item, part) => { if (!await fetchPart(turn.id, item.id, part)) throw new Error("Part did not load"); }} />
                  {/if}
                </div>
              {:else}
                <TranscriptWorkRow items={group.items} finished={store.finished.get(session)} ended={!running(turn)} started={turn.started} {now} activity={store.activityKinds.get(session)} {chunks} {session} onmedia={key => openMedia(key, 0)}
                  onopen={() => { if (turn.olderItems) void readContinuation(turn, "older"); }}
                  onload={async (item, part) => { if (!await fetchPart(turn.id, item.id, part)) throw new Error("Part did not load"); }} />
              {/if}
            {:else if group.kind === "advice"}
              <AdvisorAnswer item={group.item} {chunks} {session} onload={async (item, part) => { if (!await fetchPart(turn.id, item.id, part)) throw new Error("Part did not load"); }} />
            {:else if group.kind === "posts"}
              {#each group.item.posts ?? [] as post (post.id)}
                {@render postItem(turn, post)}
              {/each}
            {:else if group.item.kind === "text" || group.item.kind === "post"}
              {@render postItem(turn, group.item)}
            {:else if group.item.kind === "attempt_failed"}<p class="muted turn-note"><span class="slot"><Icon name="warning" size={14} /></span>{attemptFailedNote(group.item)}</p>
            {:else if group.item.kind === "compaction"}<p class="muted turn-note">{compactionNote(group.item)}</p>
            {:else if group.item.kind === "context"}{@const id = group.item.id}<div class="muted turn-note prompt-update"><span class="slot"><Icon name="edit" size={14} /></span><span><PromptUpdate sections={group.item.sections ?? []} lead="Prompt update" open={!!expandedWork[`context:${id}`]} ontoggle={() => { expandedWork[`context:${id}`] = !expandedWork[`context:${id}`]; }} /></span></div>
            {:else if group.item.kind === "too_large"}<p class="muted">This item is too large to show.</p>{/if}
          {/each}
        {/each}
        {#if turn.outcome === "failed"}<div class="failure"><span class="slot"><Icon name="warning" size={16} /></span><span>{turn.cause ? causes[turn.cause] : "The turn failed"}{#if index === turns.length - 1 && resendable.length}<button class="retry again" disabled={resending} onclick={() => void resend()}>Send again</button>{/if}</span></div>
        {:else if turn.outcome === "stopped"}<p class="muted turn-note">Stopped</p>{/if}
        {#if running(turn) && !(turn.items ?? []).some(item => timelineItemRunning(item, false))}<!-- A turn that waits on the owner is not working: the line says what it waits for, with no spinner. -->
          {#if requesting.length || asking.length}<p class="muted turn-note">{requesting.length ? "Waiting for your approval" : "Waiting for your answer"}</p>
          {:else}<p class="muted turn-note"><span class="slot"><span class="spinner" aria-hidden="true"></span></span>{workingLine(turn.started, now, store.activityKinds.get(session))}</p>{/if}{/if}
      </article>
    {/each}
    <!-- A box that failed or was lost ends the thread: the turn it held stopped there, and nothing runs until it is back. -->
    {#if clearedAt && !step}<p class="cleared-divider" role="separator"><span>Conversation cleared · <time datetime={clearedAt} title={fullTime(clearedAt)}>{formatTime(clearedAt)}</time></span></p>{/if}
    {#if boxFailed}
      {@const row = boxRow(boxFailed.box, boxFailed.cause)}
      <div class="failure box-failed" role="status"><span class="slot"><Icon name="warning" size={16} /></span><span><strong>{row.label}</strong>{#if row.cause}{` · ${row.cause}`}{/if}</span>
        {#if operate && (row.label === "Failed" || row.label === "Could not start")}<BoxRestart {session} name={sender("session", session)} onclosed={() => {}} />{/if}</div>
    {/if}
    <!-- A question waits at the end of the thread. Once answered, it is part of the input that answer becomes. -->
    {#each asking as question (question.id)}<div class="question"><QuestionCard {question} name={sender("session", session)} root={!store.sessions.get(session)?.parent} {operate} /></div>{/each}
    {#each decided as request (request.id)}<div class="question"><RequestCard {admin} {request} {store} {now} /></div>{/each}
    {#each requesting as request (request.id)}<div class="question"><RequestCard {admin} {request} {store} {now} feed /></div>{/each}
    {#if waitingSince}{@render dayMark(waitingSince, turns.at(-1)?.started)}{/if}
    {#each tailPosts as { post, queued } (post.id)}
      {#snippet body()}{@render message(post.id, post.body.text, post.body.attachments, post.id, post.at, post.body.data, undefined, post.body.dataAttachment, post.from)}{/snippet}
      {#snippet note()}<p class="owner-note queued">{queuedNote}</p>{/snippet}
      {#if post.from.kind === "owner"}{@render ownerMessage(post.id, post.at, false, body, queued && !closed ? note : undefined)}
      {:else if post.from.kind === "session" && post.from.session === session}<div class="agent-message" data-media-key={post.id}>{@render body()}</div>
      {:else}{@render inbound(post.id, post.from, post.at, body, !!post.body.attachments?.length, post.body.source)}{/if}
    {/each}
    {#each pendingPosts as post (post.id)}
      {#snippet body()}{@render message(pendingKey(post.id), post.request.text, post.request.attachments, undefined, post.at, post.request.data, undefined, undefined, { kind: "owner" })}{/snippet}
      {#snippet unsent()}<p class="owner-note unsent" role="alert">Not sent<button class="retry" onclick={() => void view.retry(post.id)}>Retry</button><button class="retry" onclick={() => view.discard(post.id)}>Discard</button></p>{/snippet}
      {#snippet slow()}<SlowSend at={post.at} />{/snippet}
      {@render ownerMessage(pendingKey(post.id), undefined, !post.failed && post.seq === undefined, body, post.failed ? unsent : post.seq === undefined ? slow : undefined)}
    {/each}
    {#if loaded && !failed && quiet}<p class="muted empty">{step ? "The worker's transcript will appear here." : "The conversation will appear here."}</p>{/if}
    {#if failed}<p class="muted" role="alert">The conversation did not load. <button class="retry" onclick={() => void load()}>Try again</button></p>{/if}
  </div>
  {#if !atBottom}<div class="latest-bar"><button class="latest" onclick={() => scroller.scrollTo({ top: scroller.scrollHeight, behavior: "smooth" })}>Jump to latest</button></div>{/if}
</div>
</div>

<style>
  .thread-frame { position: relative; display: flex; flex-direction: column; height: 100%; min-height: 0; }
  /* The gutter on both edges keeps the column centered over the composer, with or without a classic scrollbar. */
  .thread { flex: 1; min-height: 0; overflow-y: auto; scrollbar-gutter: stable both-edges; }
  .body { display: flex; flex-direction: column; gap: 12px; max-width: 784px; margin: auto; padding: 16px 24px; }
  article { display: flex; flex-direction: column; gap: 12px; min-width: 0; scroll-margin-top: 16px; }
  /* Turns part by space alone: a rule under each boxed a one-line exchange. */
  article.ended:not(:last-child) { margin-bottom: 16px; }
  .question { margin: 0 -16px; }
  /* The feed's form of the card, at the thread's own edge. */
  .question :global(.card.feed) { margin-left: 16px; }
  .day { margin: 0; color: var(--muted); font-size: 12.5px; font-weight: 600; font-variant-numeric: tabular-nums; text-align: center; }
  .cleared-divider { margin: 8px 0; display: flex; align-items: center; gap: 10px; color: var(--muted); font-size: 12.5px; font-variant-numeric: tabular-nums; text-align: center; }
  .cleared-divider::before, .cleared-divider::after { content: ""; flex: 1; border-top: 1px solid var(--line); }
  .owner-message { display: flex; flex-direction: column; align-items: flex-end; gap: 4px; }
  .bubble { max-width: 80%; min-width: 0; padding: 12px 16px; background: var(--raised); border-radius: 12px; }
  .bubble.sending { opacity: 0.5; }
  .owner-note { display: flex; gap: 12px; margin: 0; color: var(--muted); font-size: 12.5px; line-height: 1.25; }
  /* Most messages leave the queue at once. The note opens only for one that stays, so a normal send moves nothing. */
  .queued { overflow: hidden; animation: open-note 150ms ease 1s backwards; }
  @keyframes open-note { from { height: 0; opacity: 0; } to { height: 1.25em; opacity: 1; } }
  .unsent { color: var(--danger); }
  .unsent .retry { color: inherit; }
  .agent-message { min-width: 0; }
  .sent { padding-left: 14px; border-left: 2px solid var(--line); }
  .post-destination { display: flex; min-width: 0; margin-bottom: 4px; }
  /* Mirrors .bubble from the other side. */
  .agent-input { align-self: flex-start; max-width: 80%; min-width: 0; padding: 12px 16px; background: var(--raised); border-radius: 12px; }
  .agent-input .agent-sender { margin-bottom: 4px; }
  .feed-input { align-self: flex-start; max-width: 80%; min-width: 0; padding: 11px 15px; border: 1px dashed var(--firm); border-radius: 12px; background: var(--post-hover); }
  .feed-sender { display: flex; flex-wrap: wrap; align-items: center; gap: 3px 7px; margin-bottom: 6px; min-width: 0; }
  .feed-icon { display: inline-flex; align-items: center; color: var(--muted); }
  .feed-service { color: var(--text); font-size: 14px; font-weight: 600; overflow-wrap: anywhere; }
  .feed-tag { padding: 0 6px; border: 1px solid var(--line); border-radius: 999px; color: var(--muted); font-size: 11px; font-weight: 500; line-height: 18px; white-space: nowrap; }
  .feed-author { color: var(--muted); font-size: 13px; overflow-wrap: anywhere; }
  .feed-sender time { color: var(--muted); font-size: 12.5px; font-variant-numeric: tabular-nums; white-space: nowrap; }
  .service-sent-head { display: flex; flex-wrap: wrap; align-items: baseline; gap: 2px 6px; margin-bottom: 4px; color: var(--muted); font-size: 12.5px; font-variant-numeric: tabular-nums; }
  .service-sent-to { color: var(--text); font-weight: 500; overflow-wrap: anywhere; }
  .service-sent-via { overflow-wrap: anywhere; }
  .service-sent-head time { white-space: nowrap; }
  .agent-sender { display: flex; flex: none; align-items: center; gap: 8px; min-width: 0; }
  .input-line { align-items: flex-start; line-height: 24px; overflow-wrap: anywhere; }
  .agent-sender :is(a, strong) { min-width: 0; overflow: hidden; color: oklch(var(--id-name) var(--hue)); font-size: 14px; font-weight: 600; text-decoration: none; text-overflow: ellipsis; white-space: nowrap; }
  .agent-sender strong { color: var(--text); }
  .agent-sender a:hover { text-decoration: underline; }
  .agent-sender time { flex: none; color: var(--muted); font-size: 12.5px; font-variant-numeric: tabular-nums; }
  .work-fold { display: flex; flex-direction: column; gap: 6px; min-width: 0; }
  /* These rows share the work rows' grid: a 24 px icon slot and a 6 px gap, at their size. */
  .work-header, .turn-note, .failure { min-height: 24px; font-size: 14px; }
  .work-header { display: flex; align-items: center; align-self: flex-start; gap: 4px; color: var(--muted); }
  .work-header span { display: inline-flex; transform: rotate(-90deg); }
  .work-header span.open { transform: none; }
  .turn-note { display: flex; align-items: center; gap: 6px; margin: 0; }
  /* A prompt update opens to its diff below its line, so its icon stays with the first line. */
  .prompt-update { align-items: flex-start; }
  .prompt-update > span:last-child { flex: 1; min-width: 0; padding-top: 2px; }
  .failure { display: flex; gap: 6px; line-height: 24px; overflow-wrap: anywhere; }
  .failure .slot { color: var(--danger); }
  .again { margin-left: 12px; color: var(--text); font-weight: 500; text-decoration: underline; text-underline-offset: 3px; }
  .box-failed { flex-wrap: wrap; align-items: center; column-gap: 6px; row-gap: 8px; }
  .box-failed strong { color: var(--danger); font-weight: 600; }
  .box-failed :global(button) { margin-left: 6px; }
  .slot { display: inline-flex; flex: none; align-items: center; justify-content: center; width: 24px; height: 24px; }
  .spinner { width: 12px; height: 12px; border: 1.5px solid var(--muted); border-top-color: transparent; border-radius: 50%; animation: spin 1s linear infinite; }
  @keyframes spin { to { transform: rotate(360deg); } }
  .muted { color: var(--muted); }
  .empty { margin: 0; text-align: center; }
  p { overflow-wrap: anywhere; line-height: 1.45; }
  /* A fast load shows nothing; a slow one shows the shape of the thread. */
  .skeleton { display: grid; gap: 12px; animation: appear 1ms 200ms backwards; }
  @keyframes appear { from { visibility: hidden; } }
  .skeleton i { width: 60%; height: 16px; border-radius: 6px; background: var(--hover); }
  .skeleton.first i:first-child { justify-self: end; width: 40%; height: 44px; border-radius: 12px; }
  .skeleton.first i:last-child { width: 40%; }
  button { padding: 0; border: 0; background: none; color: var(--muted); font: inherit; cursor: pointer; }
  button:hover { color: var(--text); }
  button:focus-visible { outline: 2px solid var(--focus); }
  /* Sticky inside the scroller and without height, so it centers on the column and changes no scroll length. */
  .latest-bar { position: sticky; bottom: 8px; display: flex; justify-content: center; height: 0; }
  .latest { flex: none; height: 28px; padding: 0 12px; transform: translateY(-100%); border: 1px solid var(--line); border-radius: 6px; background: var(--raised); color: var(--text); font-size: 13px; font-weight: 500; }
  @media (max-width: 600px) { .thread { scrollbar-gutter: stable; } .body { padding: 12px 16px; } .feed-input { max-width: 94%; } }
  @media (pointer: coarse) { button { min-height: 40px; } .latest { height: 40px; } }
  @media (prefers-reduced-motion: reduce) {
    .spinner { animation: none; }
    .queued { animation-duration: 1ms; }
  }
</style>

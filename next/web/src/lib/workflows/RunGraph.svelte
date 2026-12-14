<script lang="ts">
  import { onMount, tick, untrack } from "svelte";
  import { SvelteMap } from "svelte/reactivity";
  import { APIError, call } from "../client.ts";
  import type { Workflow2Item, Workflow2Node, Workflow2Run } from "../contract.gen.ts";
  import type { RoomStore } from "../room.svelte.ts";
  import { INBOX, ITEMS_SHOWN, NODE_H, NODE_W, fitView, focusView, layoutGraph, zoomAt, type LayoutNode } from "./graph-layout.ts";
  import { tokenDetail, tokens } from "./workflow.ts";
  import { applyItem, applyNode, live, resultOf, runWords, span } from "./workflow.ts";
  import AgentDrawer from "./AgentDrawer.svelte";
  import Icon from "../ui/Icon.svelte";
  import Markdown from "../ui/Markdown.svelte";
  import PostData from "../ui/PostData.svelte";
  import RunNode from "./RunNode.svelte";
  import StatusPill from "../ui/StatusPill.svelte";
  import WorkflowEditor from "./WorkflowEditor.svelte";
  import WorkingDot from "../ui/WorkingDot.svelte";

  // A run as a full-screen graph over the app, at /r/<room>/w/<run>: phases are columns and lanes are rows (graph-layout.ts), drawn
  // as one CSS-transformed layer of cards over one SVG layer of edges. Drag the background to pan (one finger on a touch screen),
  // zoom with the wheel, a pinch or + and −, and 0 fits; it opens fitted when it reads so, else at 100% on what matters, and keeps
  // following a growing run until the viewer moves it.
  // The header says how the run stands, with Stop; an inbox run has a Send box, and an ended run its result. A node opens its
  // drawer, which the address keeps (?node=), so Back closes it first.
  let { store, run: id, operate, terminal, onclose, clock = Date.now }: { store: RoomStore; run: string; operate: boolean; terminal: boolean; onclose: () => void; clock?: () => number } = $props();

  // Cards, edges and the drawer follow individual rows. Only a change to placement needs a new layout snapshot.
  let byKey = $state.raw(new SvelteMap<string, Workflow2Node>());
  let nodes = $state.raw<LayoutNode[]>([]);
  let focusRevision = $state(0);
  let items = $state<Workflow2Item[]>([]);
  let read = $state<Workflow2Run>();
  let loaded = $state(false), failed = $state(false);
  let shown = $state(ITEMS_SHOWN);
  // The live summary from workflow.changed, else the last read; only a read carries the result.
  let info = $derived(store.runs.get(id) ?? read);
  let applied = $state(0);
  let current = $derived(Math.max(applied, info?.version ?? 0));
  let result = $derived(read && read.version === current && !live(read) ? read.result : undefined);
  // Remember the previous row only for keys touched during a status read, before their first event.
  let reading: Map<string, Workflow2Node | undefined> | undefined;
  let again = false;
  async function load() {
    if (reading) { again = true; return; }
    reading = new Map();
    const version = current, order = store.beginRunRead();
    try {
      const status = await call("workflow.status", { run: id, items: shown });
      // A status read started before Apply or a newer stream event can finish after it.
      if (status.run.version < current) {
        if (version < current) again = true; // Retry only if the version advanced during this read.
        else failed = true;
        return;
      }
      const snapshot = new SvelteMap(status.nodes?.map(node => [node.key, node] as const));
      if (live(status.run)) for (const [key, before] of reading) {
        const row = snapshot.get(key), latest = byKey.get(key)!;
        if (before && !row) continue; // Pruned, not a new key that arrived after the snapshot.
        // A retry can replace an agent even if one of them never got a start time.
        if (before?.agent && latest.agent === before.agent && row?.agent !== before.agent) continue;
        applyNode(snapshot, latest);
      }
      byKey = snapshot;
      nodes = [...snapshot.values()];
      items = status.items ?? []; read = status.run; failed = false;
      store.noteRun(status.run, order);
    } catch { failed = true; }
    finally { loaded = true; reading = undefined; if (again) { again = false; void load(); } }
  }
  function updateNode(node?: Workflow2Node) {
    if (!node) { void load(); return; }
    if (reading && !reading.has(node.key)) reading.set(node.key, byKey.get(node.key));
    const change = applyNode(byKey, node);
    if (change === "layout") nodes = [...byKey.values()];
    else if (change === "focus") focusRevision++;
  }
  onMount(() => {
    void load();
    return store.watchGraph(id, { name: () => info?.name, node: updateNode, item: item => { items = applyItem(items, item); } });
  });
  // A new version can end while its first status read is still in flight. Queue its final read separately.
  let missing = $derived(info && read && (info.version > read.version || (!live(info) && live(read)))
    ? `${info.version}:${live(info) ? "live" : "final"}` : undefined);
  $effect(() => { if (missing) void load(); });
  let editing = $state(false);
  let editButton: HTMLButtonElement | undefined = $state();

  // Everything that counts up shares one second. Node events carry the progress, so a live run reads again only every 30 s as
  // a backstop, and once after the stream reconnects; never two reads at once.
  let now = $state(untrack(() => clock()));
  $effect(() => {
    if (!info || !live(info)) return;
    const timer = setInterval(() => { now = clock(); }, 1000);
    const poll = setInterval(() => void load(), 30_000);
    return () => { clearInterval(timer); clearInterval(poll); };
  });

  let inbox = $derived(info?.inbox);
  let layout = $derived(layoutGraph(nodes, inbox ? { items, shown } : undefined));

  // The view: scale, then offset in viewport pixels.
  let width = $state(0), height = $state(0);
  let view = $state({ scale: 1, x: 0, y: 0 });
  let moved = $state(false), fitted = false, focused = false;
  const fit = () => { moved = false; fitted = true; view = fitView(layout.bounds, { width, height }); };
  // On open and as the run grows, until the viewer pans, zooms or fits: the whole run when it fits with a card's 13 px title at
  // 12 px or more, else 100% on what matters: the running nodes, else the failed ones, else the newest. A growing run moves the
  // view only when something to show has left it. Fit (0) shows it whole, and keeps it whole as it grows.
  const READABLE = 12 / 13;
  $effect(() => {
    if (!width || !height || moved) return;
    void layout; void focusRevision;
    untrack(() => {
      const whole = fitView(layout.bounds, { width, height });
      const state = (p: { key: string }) => byKey.get(p.key)?.state;
      const running = layout.nodes.filter(p => state(p) === "running"), failed = layout.nodes.filter(p => state(p) === "failed");
      const newest = nodes.reduce<LayoutNode | undefined>((a, b) => a && a.seq > b.seq ? a : b, undefined);
      const focus = running.length ? running : failed.length ? failed : layout.nodes.filter(p => p.key === newest?.key);
      if (fitted || whole.scale >= READABLE || !focus.length) { view = whole; focused = false; return; }
      // Above the zoom controls' band (64 px), so none hides under them.
      const target = focusView(layout.bounds, focus, { width, height: height - 64 }, 1, width <= 640 ? 16 : 32);
      const shows = (v: typeof view, p: { x: number; y: number }) => v.x + p.x * v.scale >= 0 && v.x + (p.x + NODE_W) * v.scale <= width && v.y + p.y * v.scale >= 0 && v.y + (p.y + NODE_H) * v.scale <= height - 64;
      if (!focused || focus.some(p => shows(target, p) && !shows(view, p))) view = target;
      focused = true;
    });
  });
  function zoom(factor: number, at = { x: width / 2, y: height / 2 }) { moved = true; view = zoomAt(view, factor, at); }
  // Zoomed far out, cards are blocks; "Show earlier" then moves from above the Inbox into the zoom controls, where it stays readable.
  let far = $derived(view.scale < 0.45);
  const earlier = () => { shown += ITEMS_SHOWN; void load(); };

  // Pointers: one pans, two pinch. A press becomes a drag only after it moves, so a tap still opens a card.
  let viewport: HTMLElement | undefined = $state();
  const pointers = new Map<number, { x: number; y: number }>();
  let dragging = $state(false), dragClick = false, pinch = 0;
  function down(event: PointerEvent) {
    if (event.button !== 0 || (event.target instanceof Element && event.target.closest(".controls, .earlier"))) return;
    pointers.set(event.pointerId, { x: event.clientX, y: event.clientY });
    if (pointers.size === 2) pinch = distance();
  }
  const distance = () => { const [a, b] = [...pointers.values()]; return Math.hypot(a.x - b.x, a.y - b.y); };
  function move(event: PointerEvent) {
    const last = pointers.get(event.pointerId);
    if (!last) return;
    const dx = event.clientX - last.x, dy = event.clientY - last.y;
    if (!dragging && Math.hypot(dx, dy) < 4) return;
    if (!dragging) { dragging = true; viewport?.setPointerCapture(event.pointerId); }
    pointers.set(event.pointerId, { x: event.clientX, y: event.clientY });
    moved = true;
    if (pointers.size === 1) { view = { ...view, x: view.x + dx, y: view.y + dy }; return; }
    const next = distance(), box = viewport!.getBoundingClientRect(), [a, b] = [...pointers.values()];
    view = zoomAt({ ...view, x: view.x + dx / 2, y: view.y + dy / 2 }, next / (pinch || next), { x: (a.x + b.x) / 2 - box.left, y: (a.y + b.y) / 2 - box.top });
    pinch = next;
  }
  function up(event: PointerEvent) {
    // A touch drag may produce no click. Decide afresh on every release, including on controls we don't pan.
    const tracked = pointers.delete(event.pointerId);
    dragClick = tracked && dragging && event.type === "pointerup";
    if (!pointers.size) dragging = false;
  }
  // Suppress the drag's click on a card, never a keyboard activation (detail 0).
  function swallow(event: MouseEvent) { if (dragClick && event.detail > 0) { event.stopPropagation(); event.preventDefault(); dragClick = false; } }
  // The wheel zooms about the pointer; a trackpad pinch arrives as a wheel with Ctrl and zooms faster per pixel.
  const wheel = (node: HTMLElement) => {
    const listener = (event: WheelEvent) => {
      event.preventDefault();
      const box = node.getBoundingClientRect(), pixels = event.deltaMode === 1 ? event.deltaY * 16 : event.deltaY;
      zoom(Math.exp(-pixels * (event.ctrlKey ? 0.01 : 0.0015)), { x: event.clientX - box.left, y: event.clientY - box.top });
    };
    node.addEventListener("wheel", listener, { passive: false });
    return () => node.removeEventListener("wheel", listener);
  };

  // Past a few hundred cards, only those in sight render.
  const CULL = 300;
  let visible = $derived.by(() => {
    if (layout.nodes.length <= CULL) return layout.nodes;
    const margin = 200 / view.scale, left = -view.x / view.scale - margin, top = -view.y / view.scale - margin;
    const right = left + width / view.scale + 2 * margin, bottom = top + height / view.scale + 2 * margin;
    return layout.nodes.filter(p => p.x + NODE_W > left && p.x < right && p.y + NODE_H > top && p.y < bottom);
  });

  // The open node is in the address, so Back closes it and a link keeps it.
  const nodeIn = () => new URLSearchParams(location.search).get("node") ?? undefined;
  let open = $state(nodeIn());
  let selected = $derived(open ? byKey.get(open) : undefined);
  function select(key: string) {
    if (key === open) return;
    const url = `${location.pathname}?node=${encodeURIComponent(key)}`;
    // The entry outlives the graph when Show in folder opens the room over it.
    if (open) history.replaceState(history.state, "", url);
    else history.pushState({ ...history.state, nodeBack: true }, "", url);
    open = key;
    reveal(key);
  }
  // A node the drawer would cover moves into the room left of it (the drawer is 560 px and a 12 px inset; a phone's covers all).
  function reveal(key: string) {
    const place = layout.nodes.find(p => p.key === key);
    if (!place || width <= 640) return;
    const room = width - Math.min(560, width - 24) - 24, s = view.scale;
    const left = view.x + place.x * s, right = left + NODE_W * s, top = view.y + place.y * s, bottom = top + NODE_H * s;
    if (left >= 16 && right <= room - 16 && top >= 16 && bottom <= height - 16) return;
    moved = true;
    view = { ...view, x: left < 16 || right > room - 16 ? room / 2 - (place.x + NODE_W / 2) * s : view.x, y: top < 16 || bottom > height - 16 ? height / 2 - (place.y + NODE_H / 2) * s : view.y };
  }
  function deselect() {
    const key = open;
    if (history.state?.nodeBack) history.back(); else history.replaceState(history.state, "", location.pathname);
    open = undefined;
    void tick().then(() => viewport?.querySelector<HTMLElement>(`[data-key="${CSS.escape(key ?? "")}"]`)?.focus());
  }
  // Edges that touch the open node stand out.
  let lit = $derived(new Set(open ? layout.edges.flatMap(edge => edge.from === open || edge.to === open ? [edge.from, edge.to] : []) : []));

  function keys(event: KeyboardEvent) {
    if (event.target instanceof Element && event.target.closest("dialog")) return;
    if (event.target instanceof HTMLTextAreaElement || event.target instanceof HTMLInputElement || event.metaKey || event.ctrlKey || event.altKey) return;
    if (event.key === "Escape") { event.preventDefault(); event.stopPropagation(); if (open) deselect(); else onclose(); return; }
    if (event.target instanceof Element && event.target.closest(".drawer")) return;
    const step = { ArrowLeft: [80, 0], ArrowRight: [-80, 0], ArrowUp: [0, 80], ArrowDown: [0, -80] }[event.key];
    if (event.key === "+" || event.key === "=") zoom(1.25);
    else if (event.key === "-" || event.key === "_") zoom(0.8);
    else if (event.key === "0") fit();
    else if (step) { moved = true; view = { ...view, x: view.x + step[0], y: view.y + step[1] }; }
    else return;
    event.preventDefault();
  }

  // Stop ends the whole run.
  let stopping = $state(false), problem = $state("");
  async function stop() {
    if (!info) return;
    stopping = true; problem = "";
    await call("workflow.stop", { run: info.run }).catch((error: unknown) => { problem = error instanceof APIError ? error.detail.message : "The stop did not reach the engine. Try again."; });
    stopping = false;
  }
  // An inbox run takes items from here.
  let item = $state(""), sending = $state(false), sent = $state("");
  async function send(event: SubmitEvent) {
    event.preventDefault();
    const text = item.trim();
    if (!info || !text || sending) return;
    sending = true; problem = ""; sent = "";
    try { await call("workflow.send", { room: info.room, name: info.name, text }); item = ""; sent = text; }
    catch (error) { problem = error instanceof APIError ? error.detail.message : "The item did not reach the engine. Try again."; }
    finally { sending = false; }
  }
  let showResult = $state(false);
  let outcome = $derived(resultOf(result));
  let words = $derived(info ? runWords[info.state] : undefined);
  let counts = $derived(info ? [[info.done, "done"], [info.running, "running"], [info.queued, "queued"], [info.failed, "failed"]].filter(([n]) => n).map(([n, word]) => `${n} ${word}`) : []);

  // The dot grid keeps at least 16 px between dots: zoomed out, it skips to every second, fourth… dot.
  let grid = $derived(24 * view.scale * 2 ** Math.max(0, Math.ceil(Math.log2(16 / (24 * view.scale)))));
  // A viewport plus one tile covers any pan: keep the grid origin in [-grid, 0] even when the graph crosses zero.
  const gridOffset = (offset: number) => offset - Math.ceil(offset / grid) * grid;
  let root: HTMLElement | undefined = $state();
  onMount(() => { root?.focus({ focusVisible: false } as FocusOptions); });
  const edgePath = (e: { x1: number; y1: number; x2: number; y2: number }) => { const d = Math.max(24, (e.x2 - e.x1) / 2); return `M${e.x1} ${e.y1}C${e.x1 + d} ${e.y1} ${e.x2 - d} ${e.y2} ${e.x2} ${e.y2}`; };
</script>

<svelte:window onpopstate={() => open = nodeIn()} />

<!-- svelte-ignore a11y_no_noninteractive_element_interactions (the dialog takes the graph's keys) -->
<div class="graph" role="dialog" aria-modal="true" aria-label={info ? `Workflow ${info.name}` : "Workflow"} tabindex="-1" bind:this={root} onkeydown={keys}>
  <header class="top">
    <button type="button" class="icon" aria-label="Back" title="Back" onclick={() => { if (open) deselect(); else onclose(); }}><Icon name="back" /></button>
    {#if info && words}
      <div class="title">
        <div class="name"><h1 title={info.name}>{info.name}</h1>
          {#if info.state === "running"}<span class="state working"><WorkingDot />Running</span>{:else if words.tone}<StatusPill tone={words.tone} label={words.word} />{:else}<span class="state">{words.word}{info.inbox && info.state === "idle" ? " · inbox empty" : ""}</span>{/if}</div>
        {#if info.status || info.description}<p class="line" class:said={!!info.status} title={info.status || info.description}>{info.status || info.description}</p>{/if}
      </div>
      <p class="facts">{#if info.inbox && info.waiting}<span>{info.waiting} waiting</span>{/if}{#each counts as part (part)}<span class:failed={part.endsWith(" failed")}>{part}</span>{/each}
        {#if tokens(info.usage)}<span title={tokenDetail(info.usage)}>{tokens(info.usage)} tokens</span>{/if}<span title="Elapsed">{span(info.started, info.ended, now)}</span></p>
      {#if terminal}<button type="button" class="btn edit" bind:this={editButton} onclick={() => editing = true}><Icon name="edit" />Edit script</button>{/if}
      {#if operate && live(info)}<button type="button" class="btn stop" disabled={stopping} onclick={stop}><Icon name="stop" size={14} />{stopping ? "Stopping…" : "Stop"}</button>{/if}
    {:else}<div class="title"><h1>{failed ? "Workflow" : ""}</h1></div>{/if}
  </header>

  {#if terminal && editing && info}
    <WorkflowEditor run={info} opener={editButton} onclose={() => editing = false} onapply={version => { applied = version; showResult = false; void load(); }} />
  {/if}
  {#if failed && read && read.version < current}
    <div class="sub"><p class="problem" role="alert">The updated run did not load. <button type="button" class="retry" onclick={() => void load()}>Try again</button></p></div>
  {/if}
  {#if info && ((info.inbox && live(info) && operate) || outcome || problem)}
    <div class="sub">
      {#if info.inbox && live(info) && operate}
        <form class="send" onsubmit={send}>
          <Icon name="inbox" size={16} />
          <label class="sr" for="inbox-item">Send an item to {info.name}</label>
          <input id="inbox-item" autocomplete="off" bind:value={item} placeholder={`Send an item to ${info.name}'s inbox`} readonly={sending} oninput={() => { sent = ""; problem = ""; }} />
          <button type="submit" class="btn" disabled={sending || !item.trim()}>{sending ? "Sending…" : "Send"}</button>
          {#if sent}<span class="sent" role="status"><Icon name="check" size={12} />Sent</span>{/if}
        </form>
      {/if}
      {#if outcome && info.state === "failed" && "text" in outcome}
        {@const [head, ...rest] = outcome.text.trim().split("\n")}
        <div class="failure"><span class="slot"><Icon name="warning" size={16} /></span><div class="why"><p>{head.replace(/^(Error: )?(exec failed: )?/, "")}</p>
          {#if rest.some(line => line.trim())}<details><summary><Icon name="chevron" size={12} />Details</summary><pre>{rest.map(line => line.trim()).filter(Boolean).join("\n")}</pre></details>{/if}</div></div>
      {:else if outcome}
        <div class="result">
          <button type="button" class="fold" aria-expanded={showResult} onclick={() => { showResult = !showResult; }}><Icon name="chevron" size={12} />Result
            {#if !showResult && "text" in outcome}<span class="peek">{outcome.text.split("\n").find(line => line.trim())?.replace(/^[#>*\-\s]+/, "")}</span>{/if}</button>
          {#if showResult}<div class="result-body">{#if "text" in outcome}<Markdown rhythm="thread" text={outcome.text} />{:else}<PostData value={outcome.json} />{/if}</div>{/if}
        </div>
      {/if}
      {#if problem}<p class="problem" role="alert">{problem}</p>{/if}
    </div>
  {/if}

  <div class="stage">
    <div class="surface">
      <div class="grid" style:inset="0 {-grid}px {-grid}px 0" style:background-size="{grid}px {grid}px" style:translate="{gridOffset(view.x)}px {gridOffset(view.y)}px"></div>
    </div>
    <!-- svelte-ignore a11y_no_static_element_interactions (dragging pans; the keys are on the dialog) -->
    <div class="viewport" class:dragging bind:this={viewport} bind:clientWidth={width} bind:clientHeight={height} {@attach wheel}
      onpointerdown={down} onpointermove={move} onpointerup={up} onpointercancel={up} onclickcapture={swallow}>
      <div class="layer" class:far style:translate="{view.x}px {view.y}px" style:transform="scale({view.scale})">
        <svg class="edges" style:left="{layout.bounds.x}px" style:top="{layout.bounds.y}px" width={layout.bounds.width} height={layout.bounds.height}
          viewBox="{layout.bounds.x} {layout.bounds.y} {layout.bounds.width} {layout.bounds.height}" aria-hidden="true">
          {#each layout.edges as edge (edge.from + ">" + edge.to)}
            <path d={edgePath(edge)} class:live={byKey.get(edge.to)?.state === "running"} class:lit={lit.has(edge.from) && lit.has(edge.to)} />
          {/each}
        </svg>
        {#if layout.inbox}
          <div class="inbox" style:left="{layout.inbox.x}px" style:top="{layout.inbox.y}px" style:width="{NODE_W}px" style:height="{NODE_H}px">
            <span class="label"><Icon name="inbox" size={14} />Inbox</span>
            <span class="sub-line">{info?.waiting ? `${info.waiting} waiting` : "Nothing waiting"}</span>
          </div>
          {#if layout.earlier && !far}<button type="button" class="earlier" style:left="{layout.inbox.x}px" style:top="{layout.inbox.y - 44}px" style:width="{NODE_W}px"
            onclick={earlier}>Show earlier · {layout.earlier} {layout.earlier === 1 ? "item" : "items"}</button>{/if}
        {/if}
        {#each visible as place (place.key)}{@const node = byKey.get(place.key)}
          {#if node}<RunNode {node} x={place.x} y={place.y} {now} selected={place.key === open} onopen={select} />{/if}
        {/each}
      </div>
      {#if !loaded}<div class="note" aria-busy="true"><span class="spinner" aria-hidden="true"></span>Loading the run…</div>
      {:else if failed && !read}<div class="note" role="alert">The run did not load. <button type="button" class="retry" onclick={() => void load()}>Try again</button></div>
      {:else if !nodes.length && !layout.inbox}<div class="note">{info && live(info) ? "The first node will appear here." : "This run ended before its first node."}</div>{/if}
      <div class="controls" role="toolbar" aria-label="View">
        <button type="button" aria-label="Zoom out" title="Zoom out (−)" onclick={() => zoom(0.8)}><Icon name="minus" size={14} /></button>
        <span class="zoom" aria-live="polite">{Math.round(view.scale * 100)}%</span>
        <button type="button" aria-label="Zoom in" title="Zoom in (+)" onclick={() => zoom(1.25)}><Icon name="plus" size={14} /></button>
        <span class="rule"></span>
        <button type="button" class="text" title="Fit the graph (0)" onclick={fit}>Fit</button>
        {#if layout.inbox && layout.earlier && far}<span class="rule"></span><button type="button" class="text" onclick={earlier}>Show {layout.earlier} earlier</button>{/if}
      </div>
    </div>
    {#if selected && info}{#key selected.key}<AgentDrawer run={info} node={selected} {now} {operate} onclose={deselect} />{/key}{/if}
  </div>
</div>

<style>
  /* Over everything, the app stays mounted behind it (as Settings does). */
  .graph { position: fixed; inset: 0 0 auto; height: var(--app-height, 100dvh); z-index: 6; display: flex; flex-direction: column; background: var(--bg); outline: none;
    padding: env(safe-area-inset-top) env(safe-area-inset-right) max(0px, env(safe-area-inset-bottom) - var(--keyboard, 0px)) env(safe-area-inset-left); }
  .top { flex: none; display: flex; align-items: center; gap: 12px; min-height: 56px; padding: 6px 16px 6px 8px; border-bottom: 1px solid var(--line); }
  .icon { all: unset; flex: none; display: grid; place-items: center; width: 32px; height: 32px; border-radius: 6px; color: var(--muted); cursor: pointer; }
  .icon:hover { background: var(--hover); color: var(--text); }
  .icon:focus-visible { outline: 2px solid var(--focus); }
  .title { flex: 1 1 auto; min-width: 0; display: flex; flex-direction: column; gap: 1px; }
  .name { display: flex; align-items: center; gap: 8px; min-width: 0; }
  h1 { min-width: 0; margin: 0; overflow: hidden; font-size: 16px; font-weight: 600; line-height: 1.3; text-overflow: ellipsis; white-space: nowrap; }
  .state { flex: none; color: var(--muted); font-size: 12.5px; font-weight: 500; }
  .state.working { display: inline-flex; align-items: center; gap: 6px; color: var(--success); }
  .line { margin: 0; overflow: hidden; color: var(--muted); font-size: 12.5px; line-height: 1.4; text-overflow: ellipsis; white-space: nowrap; }
  .line.said { color: var(--text); opacity: 0.85; }
  .facts { flex: none; display: flex; gap: 12px; margin: 0; color: var(--muted); font-size: 12.5px; font-variant-numeric: tabular-nums; white-space: nowrap; }
  .edit, .stop { gap: 6px; }
  .stop :global(svg) { fill: currentColor; }
  .facts .failed { color: var(--danger); }
  /* A narrow header wraps its facts onto a line of their own. */
  @media (max-width: 960px) {
    .top { flex-wrap: wrap; gap: 8px; }
    .title { flex-basis: 0; }
    .facts { order: 3; flex-basis: 100%; flex-wrap: wrap; gap: 2px 12px; padding: 0 0 4px 40px; }
    .btn { padding-inline: 8px; min-height: 36px; }
  }
  @media (max-width: 520px) {
    .edit :global(svg), .stop :global(svg) { display: none; }
    .name { flex-wrap: wrap; gap: 1px 6px; }
  }
  .sub { flex: none; display: flex; flex-direction: column; gap: 8px; padding: 8px 16px; border-bottom: 1px solid var(--line); }
  .send { display: flex; align-items: center; gap: 8px; max-width: 760px; color: var(--muted); }
  .send input { flex: 1; min-width: 0; height: 32px; padding: 0 10px; border: 1px solid var(--firm); border-radius: 6px; background: var(--raised); color: var(--text); font: inherit; font-size: 13.5px; }
  .send input::placeholder { color: var(--muted); }
  .send input:focus-visible { outline: 2px solid var(--focus); outline-offset: -1px; }
  .sent { display: inline-flex; align-items: center; gap: 4px; color: var(--success); font-size: 12.5px; }
  .sr { position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(50%); }
  .result .fold { all: unset; display: flex; align-items: center; gap: 6px; max-width: 100%; min-height: 28px; padding: 0 6px 0 2px; border-radius: 6px; font-size: 13px; font-weight: 600; cursor: pointer; }
  .result .fold:hover { background: var(--hover); }
  .result .fold:focus-visible { outline: 2px solid var(--focus); }
  .result .fold :global(svg) { flex: none; color: var(--muted); transform: rotate(-90deg); transition: transform 150ms ease-out; }
  .result .fold[aria-expanded="true"] :global(svg) { transform: none; }
  .peek { min-width: 0; overflow: hidden; color: var(--muted); font-weight: 400; text-overflow: ellipsis; white-space: nowrap; }
  .result-body { max-width: 920px; max-height: 40vh; overflow-y: auto; padding: 4px 4px 8px 20px; font-size: 14px; }
  .failure { display: flex; gap: 6px; max-width: 920px; font-size: 13.5px; line-height: 22px; }
  .why { min-width: 0; }
  .why p { margin: 0; overflow-wrap: anywhere; }
  .why summary { display: inline-flex; align-items: center; gap: 4px; color: var(--muted); font-size: 12.5px; cursor: pointer; list-style: none; }
  .why summary::-webkit-details-marker { display: none; }
  .why summary :global(svg) { transform: rotate(-90deg); transition: transform 150ms ease-out; }
  .why details[open] summary :global(svg) { transform: none; }
  .why pre { margin: 4px 0 0; max-height: 30vh; overflow: auto; color: var(--muted); font: 12px/1.6 var(--mono); white-space: pre-wrap; overflow-wrap: anywhere; }
  .slot { display: inline-flex; flex: none; align-items: center; justify-content: center; width: 24px; height: 22px; color: var(--danger); }
  .problem { margin: 0; color: var(--danger); font-size: 12.5px; }
  .stage { position: relative; flex: 1; min-height: 0; }
  /* The sunk surface with a dot grid that pans and zooms with the graph, so a move reads even where no card is. */
  .viewport { position: absolute; inset: 0; overflow: hidden; cursor: grab; touch-action: none; user-select: none; }
  /* Outside the viewport so tabbing to an offscreen card cannot scroll the background away. */
  .surface { position: absolute; inset: 0; overflow: clip; pointer-events: none; }
  .grid { position: absolute; will-change: translate; background-color: var(--sidebar);
    background-image: radial-gradient(circle, color-mix(in oklab, var(--text) 9%, transparent) 1px, transparent 1.2px); }
  .viewport.dragging { cursor: grabbing; }
  /* Hint only the translation: with will-change: transform Chromium repaints every card on every tick of the live edges. */
  .layer { position: absolute; top: 0; left: 0; transform-origin: 0 0; will-change: translate; }
  .edges { position: absolute; overflow: visible; pointer-events: none; }
  /* Zoomed far out, a card is a block in its state's tone, so the run's shape and its failures still read. */
  .layer.far :global(.node > *) { visibility: hidden; }
  .layer.far :global(.node) { background: color-mix(in oklab, var(--text) 16%, var(--sidebar)); border-color: transparent; }
  .layer.far :global(.node[data-state="running"]) { background: color-mix(in oklab, var(--success) 55%, var(--sidebar)); }
  .layer.far :global(.node[data-state="failed"]) { background: color-mix(in oklab, var(--danger) 65%, var(--sidebar)); }
  .layer.far :global(.node[data-state="queued"]) { background: color-mix(in oklab, var(--text) 7%, var(--sidebar)); }
  .layer.far :global(.node.selected) { background: var(--focus); }
  .edges path { fill: none; stroke: color-mix(in oklab, var(--text) 22%, transparent); stroke-width: 1.25; }
  .edges path.live { stroke: color-mix(in oklab, var(--success) 70%, transparent); stroke-dasharray: 5 5; animation: flow 1s linear infinite; }
  .edges path.lit { stroke: var(--focus); stroke-width: 2; }
  @keyframes flow { to { stroke-dashoffset: -10; } }
  .inbox { position: absolute; box-sizing: border-box; display: flex; flex-direction: column; justify-content: center; gap: 2px; padding: 6px 12px;
    border: 1px solid var(--firm); border-radius: 12px; background: var(--raised); }
  .inbox .label { display: flex; align-items: center; gap: 6px; font-size: 13px; font-weight: 600; }
  .inbox .sub-line { color: var(--muted); font-size: 11.5px; }
  .earlier { all: unset; box-sizing: border-box; position: absolute; height: 32px; border: 1px dashed var(--firm); border-radius: 6px; color: var(--muted); font-size: 12.5px; font-weight: 500; text-align: center; cursor: pointer; }
  .earlier:hover { color: var(--text); background: var(--hover); }
  .earlier:focus-visible { outline: 2px solid var(--focus); }
  .note { position: absolute; top: 40%; left: 50%; transform: translate(-50%, -50%); display: flex; align-items: center; gap: 8px; color: var(--muted); font-size: 14px; text-align: center; }
  .spinner { width: 12px; height: 12px; border: 1.5px solid currentColor; border-top-color: transparent; border-radius: 50%; animation: spin 1s linear infinite; }
  @keyframes spin { to { transform: rotate(360deg); } }
  .controls { position: absolute; left: 16px; bottom: 16px; display: flex; align-items: center; gap: 2px; padding: 3px; border: 1px solid var(--line); border-radius: 8px;
    background: var(--raised); box-shadow: 0 6px 20px var(--shadow-md); cursor: default; }
  .controls button { all: unset; display: grid; place-items: center; min-width: 28px; height: 28px; border-radius: 6px; color: var(--muted); cursor: pointer; }
  .controls button.text { padding: 0 8px; font-size: 12.5px; font-weight: 500; white-space: nowrap; }
  .controls button:hover { background: var(--hover); color: var(--text); }
  .controls button:focus-visible { outline: 2px solid var(--focus); }
  .zoom { min-width: 40px; color: var(--muted); font-size: 12px; text-align: center; font-variant-numeric: tabular-nums; }
  .controls .rule { width: 1px; height: 16px; margin: 0 2px; background: var(--line); }
  @media (hover: none) { .controls button { min-width: 40px; height: 40px; } }
</style>

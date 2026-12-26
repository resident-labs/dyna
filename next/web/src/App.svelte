<script lang="ts">
  import { currentStep, progress } from "./lib/todos.ts";
  import VoiceWidget from "./lib/voice/VoiceWidget.svelte";
  import { type CommandContext } from "./lib/composer-commands.ts";
  import { roomIsLive } from "./lib/source.ts";
  import { railRooms } from "./lib/rooms.ts";
  import { paneCounts, roomRoute, settingsRoute } from "./lib/routes.ts";
  import { nextArea } from "./lib/areas.ts";
  import { watchHello, watchStreamState } from "./lib/stream.ts";
  import { PageEvents } from "./lib/page-events.ts";
  import { watchConnect } from "./lib/connect-watch.ts";
  import { restartRemaining } from "./lib/engine-restarted.ts";
  import { formatTimelineDuration } from "./lib/timeline.ts";
  import { reconnectNotice } from "./lib/reconnect.ts";
  import { FormDrafts } from "./lib/form-drafts.ts";
  import { ComposerDrafts } from "./lib/composer-drafts.ts";
  import { onMount, tick, untrack } from "svelte";
  import { waitingLabel, sessionCountsLine } from "./lib/status.ts";
  import { RoomStore } from "./lib/room.svelte.ts";
  import { ForwardExpiry } from "./lib/forward-clock.ts";
  import { replaceForward, sameForward, undoForward } from "./lib/forward-state.ts";
  import { blockedBy, call, hasPendingPosts, retryDelay, type Blocked as BlockedState } from "./lib/client.ts";
  import Blocked from "./lib/ui/Blocked.svelte";
  import ConnectScreen from "./lib/ui/ConnectScreen.svelte";
  import Settings from "./lib/ui/Settings.svelte";
  import { linkCode } from "./lib/devices.ts";
  import Feed from "./lib/ui/Feed.svelte";
  import FeedDepthControl from "./lib/ui/FeedDepthControl.svelte";
  import { loadCommentary, loadFeedDepth, saveCommentary, saveFeedDepth, sessionDepths, type FeedDepth } from "./lib/feed-depth.ts";
  import SessionThread from "./lib/ui/SessionThread.svelte";
  import StatusPill from "./lib/ui/StatusPill.svelte";
  import Composer from "./lib/ui/Composer.svelte";
  import { mentionOf } from "./lib/name-problem.ts";
  import RenameSession from "./lib/ui/RenameSession.svelte";
  import SessionRow from "./lib/ui/SessionRow.svelte";
  import SessionActions from "./lib/ui/SessionActions.svelte";
  import AboutPanel from "./lib/ui/AboutPanel.svelte";
  import HostFoot from "./lib/ui/HostFoot.svelte";
  import VirtualList from "./lib/ui/VirtualList.svelte";
  import Icon from "./lib/ui/Icon.svelte";
  import Avatar, { setSessionLabels } from "./lib/ui/Avatar.svelte";
  import { setVisualActions } from "./lib/ui/InlineVisual.svelte";
  import { setMentionLinks, setPathLinks } from "./lib/ui/Markdown.svelte";
  import FilesTree from "./lib/ui/FilesTree.svelte";
  import FileBrowser, { type FileRequest } from "./lib/files/FileBrowser.svelte";
  import { setSharedFolder } from "./lib/shared.ts";
  import { panelTab, type PanelTab } from "./lib/panel-tabs.ts";
  import RoomIntro from "./lib/ui/RoomIntro.svelte";
  import { boxReason, count, quoted, turnReason, waits, type Quote } from "./lib/feed.ts";
  import { sessionTree, type TreeRow } from "./lib/session-tree.ts";
  import { activityLabel } from "./lib/steps.ts";
  import { FileDraft } from "./lib/attach.svelte.ts";
  import ComputerView from "./lib/ui/ComputerView.svelte";
  import JobsTool from "./lib/ui/JobsTool.svelte";
  import HeaderActions from "./lib/ui/HeaderActions.svelte";
  import TerminalTool from "./lib/ui/TerminalTool.svelte";
  import TermDock from "./lib/ui/TermDock.svelte";
  import RunStrip from "./lib/workflows/RunStrip.svelte";
  import RunGraph from "./lib/workflows/RunGraph.svelte";
  import { graphPath, graphRoute } from "./lib/workflows/workflow.ts";
  import Home from "./lib/ui/Home.svelte";
  import Palette from "./lib/ui/Palette.svelte";
  import ConfirmHost from "./lib/ui/ConfirmHost.svelte";
  import { remember, visits, type Item } from "./lib/palette.ts";
  import type { SearchCall } from "./lib/search.svelte.ts";
  import { MediaQuery, SvelteMap, SvelteSet } from "svelte/reactivity";
  import RoomMenu from "./lib/ui/RoomMenu.svelte";
  import RequestsPanel from "./lib/ui/RequestsPanel.svelte";
  import Instructions from "./lib/ui/Instructions.svelte";
  import NewSession from "./lib/ui/NewSession.svelte";
  import NewRoom from "./lib/ui/NewRoom.svelte";
  import { Attention } from "./lib/attention.svelte.ts";
  import { mentionable, mentionTargets, parseMentions, roomMentions } from "./lib/mentions.ts";
  import { distinctInitials } from "./lib/identity.ts";
  import { computerPlace, fitted, type Rect } from "./lib/float.ts";
  import { pinPage } from "./lib/viewport.ts";
  import type { Attachment, Conversation, EngineRestart, PostRequest, RoomID } from "./lib/contract.gen.ts";
  // A pairing link leaves the address bar and history at once, whatever this browser's state. Only a signed-out page uses it.
  const move = new URLSearchParams(location.hash.slice(1));
  const moveData = move.has("route") ? move : new URLSearchParams(sessionStorage.getItem("dyna-connect-move") ?? "");
  let routeNotice = $state(moveData.get("route") ?? "");
  if (move.has("route")) sessionStorage.setItem("dyna-connect-move", move.toString());
  if (move.has("route")) history.replaceState(null, "", location.pathname + location.search);
  const pairCode = linkCode(window.location.hash);
  if (window.location.hash.includes("pair=")) history.replaceState(null, "", window.location.pathname + window.location.search);
  const formDrafts = new FormDrafts();
  function formEvent(event: FocusEvent | Event) {
    const control = event.target;
    // Clearing a restored composer draft should clear work, not mark a form edited.
    if (control instanceof HTMLTextAreaElement && control.hasAttribute("data-conversation-draft")) return;
    if (control instanceof HTMLInputElement || control instanceof HTMLTextAreaElement) {
      if (event.type === "focusin") formDrafts.focus(control); else formDrafts.input(control);
    }
  }
  let firstBuild: string | undefined;
  let reloadPending = $state(false);
  let mainWidth = $state(4096);
  let mainHeight = $state(0);
  // The engine restarts once, even though each room gets its own history entry.
  let restart = $state.raw<EngineRestart>();
  const dismissedRestart = "dyna.dismissedRestart";
  function dismissRestart() {
    if (restart) sessionStorage.setItem(dismissedRestart, restart.at);
    restart = undefined;
  }
  $effect(() => {
    if (!restart) return;
    const timer = setTimeout(() => { restart = undefined; }, restartRemaining(restart.at, Date.now()));
    return () => clearTimeout(timer);
  });
  function hasWork(): boolean {
    const focused = document.activeElement;
    return hasPendingPosts() || Object.values(drafts).some(Boolean) || Object.values(quotes).some(Boolean) ||
      Object.values(unsent).some(list => list.length) || [...fileDrafts.values()].some(draft => draft.items.length > 0) ||
      formDrafts.pending(document.querySelectorAll<HTMLInputElement | HTMLTextAreaElement>("input, textarea")) ||
      terminals?.hasInput() || ((focused instanceof HTMLInputElement || focused instanceof HTMLTextAreaElement) && !!focused.value);
  }
  watchHello(({ build, restart: current }) => {
    if (!current || !restartRemaining(current.at, Date.now())) restart = undefined;
    else if (current.at !== restart?.at && current.at !== sessionStorage.getItem(dismissedRestart)) restart = current;
    if (firstBuild === undefined) { firstBuild = build; return; }
    if (build === firstBuild || reloadPending) return;
    if (hasWork()) reloadPending = true; else location.reload();
  });
  let reconnecting = $state(false);
  const reconnect = reconnectNotice(on => { reconnecting = on; });
  // Unlike a reload, a route change cannot read this origin's saved draft.
  const routes = watchConnect(() => hasWork() || !!savedDrafts.draft(key, drafts[key]));
  watchStreamState(up => { reconnect(up); routes.stream(up); });
  const events = new PageEvents();
  const attention = new Attention(events.connect);
  $effect(() => () => { events.close(); attention.close(); routes.stop(); });
  const hasRoom = (id: RoomID) => roomIsLive(attention.rooms, id);
  let rooms = $derived([...attention.rooms.values()]);
  let shownRooms = $derived(railRooms(rooms));
  // Distinct initials for every room avatar, so two rooms never look alike on the rail.
  let initials = $derived(distinctInitials(rooms.map(item => item.name)));
  // While the engine is not reachable, open runs again by itself: after a growing wait while the page is visible, and at
  // once when a hidden page becomes visible again. Try again runs it at once.
  // An open runs alone, so Try again or a wake during one adds no second stream; none starts after stop.
  function retrying(open: () => Promise<BlockedState | undefined>) {
    let tries = 0;
    let timer: ReturnType<typeof setTimeout> | undefined;
    let pending = false, stopped = false, failing = false;
    const run = () => {
      if (pending || stopped) return;
      clearTimeout(timer);
      pending = true;
      void open().then(state => {
        pending = false;
        failing = state === "unreachable" || state === "sign-in-unavailable" || state === "renew-wait";
        if (stopped) return;
        if (!failing) { tries = 0; return; }
        if (document.visibilityState === "visible") timer = setTimeout(run, retryDelay(tries++));
      });
    };
    const wake = () => { if (document.visibilityState === "hidden") clearTimeout(timer); else if (failing) run(); };
    document.addEventListener("visibilitychange", wake);
    return { run, stop: () => { stopped = true; clearTimeout(timer); document.removeEventListener("visibilitychange", wake); } };
  }
  // room.list failing blocks the whole page: the owner is signed out, or the engine is not reachable.
  let blocked: BlockedState | undefined = $state();
  let roomsLoaded = $state(false);
  let firstRoom = $state(false);
  const connect = retrying(() => attention.open().then(() => { blocked = undefined; roomsLoaded = true; if (!attention.rooms.size) firstRoom = true; return undefined; },
    (error: unknown) => (blocked = blockedBy(error) ?? "unreachable"))).run;
  connect();
  const initialPath = window.location.pathname;
  let path = $state(initialPath);
  // Settings opens over the app, so the page behind it keeps its stream, its draft and its feed position.
  const isSettings = (where: string) => settingsRoute.test(where);
  // A run's graph opens over its room the same way; opened by its link, its room's feed is behind it.
  const graphRoom = (where: string) => graphRoute.exec(where)?.[1];
  const initialGraphRoom = graphRoom(initialPath);
  const initialBehind = isSettings(initialPath) ? "/" : initialGraphRoom ? `/r/${initialGraphRoom}` : initialPath;
  let behind = $state(initialBehind);
  let inSettings = $derived(isSettings(path));
  const sectionFor = (path: string) => /\/instructions\/?$/.test(path) ? "instructions" : /\/r\/[^/]+\/new\/?$/.test(path) ? "new-session" : /^\/rooms\/new\/?$/.test(path) ? "new-room" : undefined;
  function follow() {
    fileRequest = undefined;
    const previousRoom = (isSettings(path) ? behind : path).match(/^\/r\/([^/]+)/)?.[1];
    const nextRoom = window.location.pathname.match(/^\/r\/([^/]+)/)?.[1];
    if (nextRoom && nextRoom !== previousRoom) { routeNotice = ""; sessionStorage.removeItem("dyna-connect-move"); }
    path = window.location.pathname;
    if (/^\/r\/[^/]+/.test(path)) firstRoom = false;
    if (inSettings) return;
    const over = graphRoom(path);
    if (over) { if (behind.match(/^\/r\/([^/]+)/)?.[1] !== over) behind = `/r/${over}`; return; }
    behind = path;
    section = sectionFor(path);
  }
  window.addEventListener("popstate", follow);
  function dismissRequests(event: MouseEvent) {
    if (section === "requests" && event.target instanceof Node && !page?.contains(event.target) && !requestsButton?.contains(event.target)) section = undefined;
  }
  // The requests view shows in place of the conversation until Back, Escape or the control that opened it.
  let section: "requests" | "instructions" | "new-session" | "new-room" | undefined = $state(sectionFor(initialBehind));
  let requestsButton: HTMLButtonElement | undefined = $state();
  function openInstructions() {
    history.pushState({ instructionsBack: behind }, "", `/r/${encodeURIComponent(room!)}/instructions`);
    panel = false;
    follow();
  }
  function openNew(kind: "session" | "room") {
    history.pushState({ instructionsBack: behind }, "", kind === "room" ? "/rooms/new" : `/r/${encodeURIComponent(room!)}/new`);
    panel = false;
    follow();
  }
  async function closeSection(tapped = false) {
    if (section === "instructions" || section === "new-session" || section === "new-room") {
      if (history.state?.instructionsBack) history.back();
      else { history.replaceState(null, "", room ? `/r/${encodeURIComponent(room)}` : "/"); follow(); }
      return;
    }
    section = undefined;
    await tick();
    requestsButton?.focus({ focusVisible: !tapped });
  }
  // A link to a room the engine does not list, or to a path the app has no page for, shows a load error in Home's
  // place. Until the room list loads, a room link is trusted, so a known room opens without a flash.
  // Room, session and instructions paths are routes; other paths show no page.
  const route = $derived(roomRoute.exec(behind));
  const asked = $derived(route?.[1] && decodeURIComponent(route[1]));
  let room = $derived(asked && (!roomsLoaded || attention.rooms.has(asked)) ? asked : undefined);
  let lost: "room" | "page" | undefined = $derived(room || behind === "/" || section === "new-room" ? undefined : asked ? "room" : "page");
  let session = $derived(room && route?.[2] ? decodeURIComponent(route[2]) : undefined);
  $effect(() => {
    if (!room) return;
    const key = "dyna.recent-places";
    localStorage.setItem(key, JSON.stringify(remember(visits(localStorage.getItem(key)), { room, session })));
  });
  // Derived, not set in the effect below: the room's views render with the store of the room they show.
  let store = $derived(room ? new RoomStore(room, events.connect) : undefined);
  const chosenDepths = new SvelteMap<string, FeedDepth>();
  let feedDepth = $derived(room ? chosenDepths.get(room) ?? loadFeedDepth(room, () => localStorage) : "all");
  const chosenCommentary = new SvelteMap<string, boolean>();
  let commentary = $derived(room ? chosenCommentary.get(room) ?? loadCommentary(room, () => localStorage) : false);
  function chooseCommentary(on: boolean) {
    if (!room) return;
    chosenCommentary.set(room, on);
    saveCommentary(room, on, () => localStorage);
  }
  let depths = $derived(sessionDepths([...store?.sessions.values() ?? []]));
  function chooseDepth(value: FeedDepth) {
    if (!room) return;
    chosenDepths.set(room, value);
    saveFeedDepth(room, value, () => localStorage);
  }
  // The same rule per room for its open sessions.
  let sessionInitials = $derived(distinctInitials([...store?.names.values() ?? []]));
  setSessionLabels(() => sessionInitials);
  // Opens the shown room again; the effect below sets it for each room.
  let reopen = $state(() => {});
  // Before the template renders: a window waits for the room's lists, so the stream resumes after everything it read.
  $effect.pre(() => {
    // Home has no room, so no room controls or panels may show one.
    const current = store;
    if (!current) return;
    const opening = retrying(() => current.open().then(() => current.ready ? undefined : blockedBy(current.error)));
    reopen = opening.run;
    opening.run();
    return () => { opening.stop(); current.close(); };
  });
  // A room that failed to open is unavailable, for the same reasons as the page or its own; later load errors show inside the feed.
  // The open graph's run, when its room is the one shown.
  let graphRun = $derived.by(() => { const match = graphRoute.exec(path); return room && match && decodeURIComponent(match[1]) === room ? decodeURIComponent(match[2]) : undefined; });
  function openRun(event: MouseEvent, run: string) {
    if (room) go(event, graphPath(room, run));
  }
  function closeGraph() {
    if (history.state?.graphBack) history.back();
    else { history.replaceState(null, "", behind); follow(); }
  }

  let unavailable: BlockedState | "room" | undefined = $derived(!store || store.ready || store.error === undefined ? undefined : blockedBy(store.error) ?? "room");
  const navigate = (event: MouseEvent & { currentTarget: HTMLAnchorElement }) => go(event, event.currentTarget.href);
  function go(event: MouseEvent, href: string) {
    if (event.button || event.metaKey || event.ctrlKey || event.shiftKey) return;
    event.preventDefault();
    // Strip and message links both open a graph over the current history entry. A direct visit has no such entry.
    history.pushState(graphRoom(new URL(href, location.href).pathname) ? { graphBack: true } : null, "", href);
    follow();
  }
  const otherRooms = (from: RoomStore, own: string) =>
    roomMentions([...attention.rooms.values()].filter(({ id }) => hasRoom(id)), own, mentionTargets(from.names, from.sessions, from.oldNames).keys());
  let reachable = $derived(store ? otherRooms(store, store.room) : new Map<string, string>());
  let mentioned = $derived(store ? mentionTargets(store.names, store.sessions, store.oldNames) : new Map<string, string>());
  let fileRequest = $state.raw<FileRequest>();
  let folderTarget = $state<{ path: string; conversation: string; request: number }>();
  setPathLinks((path, source) => { fileRequest = { path, source }; });
  setSharedFolder(path => {
    const conversation = key;
    fileRequest = undefined;
    // Files is behind the graph. Back should return to the agent's conversation.
    if (graphRun) { history.pushState(null, "", behind); follow(); }
    tabs.set(conversation, "files");
    // Reveal after the sheet is visible; the file row takes focus once it renders, not the sheet.
    void showPanel(true, false, { focus: false, keep: false }).then(() => {
      folderTarget = { path, conversation, request: (folderTarget?.request ?? 0) + 1 };
    });
  });
  setMentionLinks(() => ({ room: store?.room ?? "", sessions: mentioned, rooms: reachable, open: go }));
  // A link to a DM closes a phone's panel. When wide, the link may leave with the list as About opens, and focus goes to the panel.
  function openSession(event: MouseEvent & { currentTarget: HTMLAnchorElement }) {
    navigate(event);
    if (!event.defaultPrevented) return;
    if (!wide.current) void showPanel(false, event.detail > 0);
    else void tick().then(() => { if (document.activeElement === document.body) members?.focus(); });
  }
  let home: Conversation = $derived(session ? { kind: "dm", session } : { kind: "feed" });
  // A visual replies in the conversation being read, regardless of who posted it.
  setVisualActions({
    send: text => call("post", { room: store!.room, text, home: home.kind === "dm" ? home : undefined }),
    canShare: () => attention.can("admin"),
  });
  // The sessions panel lists each child under its parent. Closed sessions leave it. As in v1, a session with
  // children folds its subtree, and its row counts the hidden sessions; folds last for this page view.
  // Siblings sort by the most urgent status in their subtree: what needs the owner, then working, then idle. Two or
  // more idle siblings fold into one "N idle" row that opens in place, so a room of 100 sessions shows its work first.
  const folded = new SvelteSet<string>();
  const openIdle = new SvelteSet<string>();
  type SessionListRow = TreeRow | { kind: "new-session" };
  const treeKey = (entry: SessionListRow) => entry.kind === "new-session" ? "new-session" : entry.kind === "idle" ? `idle ${entry.key}` : entry.kind === "heading" ? `heading ${entry.label}` : entry.session.session;
  // A row's menu of actions. A right click or the Menu key opens it at the pointer, and the row's More button opens it
  // under the button. It closes with its session, and a button that opened it toggles it.
  let acting: { session: string; anchor: DOMRect; side: "start" | "end"; trigger: HTMLElement } | undefined = $state();
  // The session whose row is a name field. It ends with its session, and focus goes back to the row.
  let renaming: string | undefined = $state();
  async function stopRenaming(refocus: boolean) {
    const id = renaming;
    renaming = undefined;
    await tick();
    if (refocus && id) members?.querySelector<HTMLElement>(`a.member[data-key="${CSS.escape(id)}"]`)?.focus();
  }
  function act(event: MouseEvent & { currentTarget: HTMLElement }, id: string, anchor: DOMRect, side: "start" | "end") {
    if (!attention.can("operate")) return;
    event.preventDefault();
    if (acting?.trigger === event.currentTarget) stopActing(true);
    else acting = { session: id, anchor, side, trigger: event.currentTarget };
  }
  function stopActing(refocus: boolean) {
    const trigger = acting?.trigger;
    acting = undefined;
    if (refocus && trigger?.isConnected) trigger.focus();
  }
  $effect.pre(() => { if (acting && !store?.sessions.has(acting.session)) acting = undefined; });
  let sessionList: VirtualList<SessionListRow> | undefined = $state();
  const starting = (id: string) => { const box = store?.boxes.get(id); return box === "pending" || box === "creating" || box === "starting"; };
  let tree = $derived(sessionTree(store?.members ?? [], store?.statuses() ?? new Map(), starting, session, folded, openIdle));
  let sessionRows: SessionListRow[] = $derived(attention.can("operate") ? [...tree, { kind: "new-session" }] : tree);
  // Left folds a parent's subtree and Right opens it, on its row or its chevron.
  function fold(event: KeyboardEvent, id: string) {
    if (event.key !== "ArrowLeft" && event.key !== "ArrowRight") return;
    event.preventDefault();
    if (event.key === "ArrowLeft") folded.add(id); else folded.delete(id);
  }
  // Drafts and failed sends belong to one conversation, keyed by room and session. A failed send shows in its
  // feed with Retry, also after the owner leaves and comes back; raw keeps each request's identity for onsettled.
  let drafts: Record<string, string> = $state({});
  // A draft that is not in memory yet comes from localStorage, so a reload keeps the text. Composer and send both read it this way.
  const savedDrafts = new ComposerDrafts(() => localStorage);
  // Revisions survive Composer remounts, including an edit back to the same text.
  const draftRevisions = new Map<string, number>();
  function editDraft(to: string, text: string) {
    draftRevisions.set(to, (draftRevisions.get(to) ?? 0) + 1);
    drafts[to] = text;
    savedDrafts.save(to, text);
  }
  function clearDraft(to: string) {
    draftRevisions.set(to, (draftRevisions.get(to) ?? 0) + 1);
    drafts[to] = "";
    savedDrafts.clear(to);
  }
  let unsent: Record<string, PostRequest[]> = $state.raw({});
  const keyOf = (request: PostRequest) => `${request.room}/${request.home?.session ?? ""}`;
  const keep = (request: PostRequest) => { unsent = { ...unsent, [keyOf(request)]: [...unsent[keyOf(request)] ?? [], request] }; };
  const settle = (request: PostRequest) => { unsent = { ...unsent, [keyOf(request)]: (unsent[keyOf(request)] ?? []).filter(kept => kept !== request) }; };
  // A forwarded post waits in its conversation's composer like a draft.
  let quotes: Record<string, Quote | undefined> = $state({});
  let replaced: Record<string, Quote | undefined> = $state({});
  const expiry = new ForwardExpiry(conversation => { replaced[conversation] = undefined; });
  function clearReplacement() { expiry.clear(key); replaced[key] = undefined; }
  function forward(quote: Quote) {
    if (sameForward(quotes[key], quote)) { composer?.focus({ preventScroll: true }); return; }
    clearReplacement();
    const next = replaceForward({ quote: quotes[key] }, quote);
    if (next.previous) {
      replaced[key] = next.previous;
      expiry.start(key);
    }
    quotes[key] = next.quote;
    composer?.focus({ preventScroll: true });
  }
  // Each conversation keeps its own draft files; FileDraft is reactive inside, so a plain map holds them.
  const fileDrafts = new Map<string, FileDraft>();
  const files = (key: string) => { let draft = fileDrafts.get(key); if (!draft) fileDrafts.set(key, draft = new FileDraft(key.split("/")[0])); return draft; };
  let key = $derived(`${room}/${session ?? ""}`);
  // Pausing stops new turns in the room; attention keeps the state current from the stream.
  let paused = $derived(attention.rooms.get(room ?? "")?.paused ?? false);
  // The oldest open question stays in reach above the message box, however far the room has moved on. A session's own page
  // already ends with its question.
  let questions = $derived(store?.pendingQuestions() ?? []);
  let question = $derived(questions[0]);
  let deleting = $derived(attention.rooms.get(room ?? "")?.deleting ?? false);
  // The room whose last pause or resume failed, so another room keeps its own line.
  let pauseFailed: string | undefined = $state();
  function pause() {
    pauseFailed = undefined;
    const target = room;
    if (target) void call("room.pause", { room: target, paused: !paused }).catch(() => { pauseFailed = target; });
  }
  // A DM's running turn, which the composer can stop.
  const stopOf = (running: string | undefined) => {
    const current = store;
    if (!running || !current || (!current.running(running) && !current.starting(running))) return undefined;
    return { stopping: current.stopping.has(running), failed: current.stopFailed.has(running), run: () => current.stop(running) };
  };
  let stop = $derived(stopOf(session));
  // Sends the draft of the open conversation, or of dm's DM from the computer's chat bar. A DM that is not open sends
  // directly, and a post that does not send waits as a failed row in that DM for Retry.
  function commandContext(dm = session): CommandContext {
    const targetRoom = room!, current = store!, destination = { room: targetRoom, store: current, thread, view }, to = targetRoom + "/" + (dm ?? "");
    // Capture at invocation, not when this render's context is created. No post or clear after an API wait reads a newer draft.
    function capture() {
      const draft = files(to);
      return { revision: draftRevisions.get(to) ?? 0, quote: quotes[to], draft,
        fileIds: draft.items.map(item => item.id), attachments: [...draft.ready] };
    }
    let submitted: ReturnType<typeof capture>;
    function clearOwnedText() {
      if ((draftRevisions.get(to) ?? 0) === submitted.revision) clearDraft(to);
    }
    return {
      dm: !!dm,
      start: async (profile, brief) => {
        submitted = capture();
        const result = await call("session.start", { clientId: crypto.randomUUID(), room: targetRoom, profile, brief });
        startingBriefs[result.session] = brief;
        openLocation(targetRoom, result.session);
      },
      switchProfile: async profile => {
        submitted = capture();
        await call("session.set_profile", { session: dm!, profile });
      },
      send: text => {
        const { quote, draft, fileIds, attachments } = submitted;
        clearOwnedText();
        for (const id of fileIds) draft.remove(id);
        if (quotes[to] === quote) {
          quotes[to] = undefined;
          expiry.clear(to);
          replaced[to] = undefined;
        }
        deliver(dm, text, quote, [...quote?.attachments ?? [], ...attachments], destination);
      },
      // Room starts and switch-only commands consume text, never files or a quote.
      clear: clearOwnedText,
    };
  }
  function send(dm = session) {
    if (!store || !room) return;
    const to = room + "/" + (dm ?? "");
    const text = savedDrafts.draft(to, drafts[to]), quote = quotes[to], draft = files(to);
    if (draft.busy || (!text.trim() && !quote && !draft.items.length)) return;
    const attachments = [...quote?.attachments ?? [], ...draft.take()];
    clearDraft(to);
    quotes[to] = undefined;
    if (to === key) clearReplacement();
    deliver(dm, text, quote, attachments, { room, store, thread, view });
  }
  function deliver(dm: string | undefined, text: string, quote: Quote | undefined, attachments: Attachment[],
    destination: { room: string; store: RoomStore; thread: SessionThread | undefined; view: Feed | undefined }) {
    const { room: targetRoom, store: targetStore, thread: targetThread, view: targetView } = destination;
    // The engine refuses mentions on a DM post; in the feed, @names of open sessions and of other rooms become mentions.
    // Mentions come from the owner's own words only, so an @name inside a forwarded post wakes nobody.
    const post = dm ? { text, mentions: [] } : parseMentions(text, targetStore.sessions.values(), [...targetStore.oldNames].filter(([id]) => targetStore.sessions.has(id)).map(([, name]) => name), otherRooms(targetStore, targetRoom).keys());
    // A forward carries the post's files; the engine keeps each file once, by hash, for every conversation.
    const request: PostRequest = { room: targetRoom, data: quote?.data, text: quote ? quoted(quote, post.text) : post.text, mentions: post.mentions.length ? post.mentions : undefined,
      home: dm ? { kind: "dm", session: dm } : undefined, attachments: attachments.length ? attachments : undefined };
    if (dm && dm === session && targetRoom === room && targetThread && targetThread === thread) void targetThread.send(request);
    else if (dm) void call("post", request).catch(() => keep(request));
    else void targetView?.send(request);
  }
  let view: Feed | undefined = $state();
  let thread: SessionThread | undefined = $state();
  let rail: HTMLElement | undefined = $state();
  let feed: HTMLDivElement | undefined = $state();
  let page: HTMLElement | undefined = $state();
  let composer: HTMLTextAreaElement | undefined = $state();
  let composerBox: Composer | undefined = $state();
  // Files dragged over the center column show a muted outline. A drop adds them to the open draft while the composer shows.
  let dropping = $state(false);
  const hasFiles = (event: DragEvent) => !!event.dataTransfer?.types.includes("Files");
  function dragOver(event: DragEvent) {
    if (!composerBox || !hasFiles(event)) return;
    event.preventDefault();
    dropping = true;
  }
  function dragLeave(event: DragEvent & { currentTarget: HTMLElement }) {
    if (!event.currentTarget.contains(event.relatedTarget instanceof Node ? event.relatedTarget : null)) dropping = false;
  }
  function drop(event: DragEvent) {
    dropping = false;
    if (!composerBox || !hasFiles(event)) return;
    event.preventDefault();
    composerBox.addFiles(event.dataTransfer?.files ?? []);
    composer?.focus();
  }
  let members: HTMLElement | undefined = $state();
  let computer: HTMLElement | undefined = $state();
  let terminals: TermDock | undefined = $state();
  let jobsTool: JobsTool | undefined = $state();
  let roomMenu: RoomMenu | undefined = $state();
  // A right click on a room's rail icon opens its menu at the pointer, opening the room first if needed. The Menu key
  // reports no pointer, so it opens beside the icon.
  let roomMenuAt: { room: string; x: number; y: number; trigger: HTMLElement } | undefined = $state();
  function roomContext(event: MouseEvent & { currentTarget: HTMLElement }, id: string) {
    if (phone.current) return;
    event.preventDefault();
    const box = event.currentTarget.getBoundingClientRect();
    roomMenuAt = { room: id, x: event.clientX || box.right, y: event.clientY || box.top, trigger: event.currentTarget };
    if (id !== room || inSettings) openLocation(id);
  }
  $effect(() => {
    if (!roomMenuAt || roomMenuAt.room !== room || !roomMenu) return;
    roomMenu.openAt(roomMenuAt);
    roomMenuAt = undefined;
  });
  let settings: HTMLElement | undefined = $state();
  let settingsMenu: HTMLButtonElement | undefined = $state();
  let work: HTMLElement | undefined = $state();
  let dock: HTMLElement | undefined = $state();
  let palette = $state(false);
  let paletteOpener: HTMLElement | undefined;
  let jumpSeq: number | undefined = $state();
  let startingBriefs: Record<string, string> = $state({});
  const searchPosts: SearchCall = request => call("post.search", request);
  function closePalette() {
    palette = false;
    void tick().then(() => (paletteOpener?.isConnected ? paletteOpener : composer)?.focus());
  }
  function paletteOpen(item: Item) {
    closePalette();
    if (item.kind === "more") return;
    if (item.kind === "action") {
      if (item.action.id === "new-session") openNew("session");
      else if (item.action.id === "new-room") openNew("room");
      else if (item.action.id === "pause") pause();
      else if (item.action.id === "requests") { if (inSettings) { history.pushState(null, "", behind); follow(); } section = "requests"; }
      else {
        const path = item.action.id === "settings-pane" ? `/settings/${encodeURIComponent(item.action.pane)}`
          : item.action.id === "theme" ? "/settings/appearance" : "/settings";
        history.pushState(null, "", path); follow();
      }
      return;
    }
    const targetRoom = item.kind === "room" ? item.room.id : item.kind === "session" ? item.session.room : item.post.room;
    const targetSession = item.kind === "session" ? item.session.id : item.kind === "message" && item.post.home.kind === "dm" ? item.post.home.session : undefined;
    const seq = item.kind === "message" ? item.post.seq : undefined;
    openLocation(targetRoom, targetSession, seq);
  }
  function openLocation(targetRoom: string, targetSession?: string, seq?: number) {
    jumpSeq = undefined;
    history.pushState(null, "", `/r/${encodeURIComponent(targetRoom)}${targetSession ? `/s/${encodeURIComponent(targetSession)}` : ""}`);
    follow();
    if (seq !== undefined) void tick().then(() => { jumpSeq = seq; });
  }
  // F6 (mod+F6 in a browser) moves focus between areas; Shift goes back.
  let goKey = 0;
  function cycle(event: KeyboardEvent) {
    if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === "k") {
      event.preventDefault();
      if (!palette) { paletteOpener = document.activeElement instanceof HTMLElement ? document.activeElement : undefined; palette = true; }
      return;
    }
    if (palette) return;
    if (room && (event.ctrlKey || event.metaKey) && event.key.toLowerCase() === "b") {
      event.preventDefault();
      void showPanel(!panelShown);
      return;
    }
    if ((event.ctrlKey || event.metaKey) && event.key === ",") {
      event.preventDefault();
      history.pushState(null, "", "/settings");
      follow();
      return;
    }
    const editing = event.target instanceof HTMLElement && (event.target.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(event.target.tagName));
    if (!editing && !event.ctrlKey && !event.metaKey && !event.altKey) {
      if (event.key.toLowerCase() === "r" && goKey && event.timeStamp - goKey < 1000 && room) {
        event.preventDefault();
        if (inSettings) { history.pushState(null, "", behind); follow(); }
        section = "requests";
      }
      goKey = event.key.toLowerCase() === "g" ? event.timeStamp : 0;
    }
    if (event.key === "Escape" && document.querySelector(".media-viewer[open]")) return;
    if (event.key === "Escape" && drawer) void showDrawer(false);
    else if (event.key === "Escape" && panel && !wide.current) void showPanel(false);
    else if (event.key === "Escape" && section && !inSettings) void closeSection();
    if (event.key !== "F6") return;
    event.preventDefault();
    if (covered) return;
    // Only areas on screen take part; below 761 px the closed sessions panel has no boxes.
    // The requests view takes the place of the feed and the composer. A Settings list page's list and detail are stops
    // inside the section, marked data-f6; a phone's list behind an open detail is hidden, so it is skipped.
    const areas = (inSettings ? [rail, settings, ...(settings?.querySelectorAll<HTMLElement>("[data-f6]") ?? [])] : [rail, section ? page : feed, section ? undefined : composer, dock, work, members, computer])
      .filter(area => area != null)
      .filter(area => area.checkVisibility({ visibilityProperty: true }));
    areas[nextArea(areas, document.activeElement, event.shiftKey)].focus();
  }
  // Up and Down move between the sessions in the tree and its idle folds; Enter opens one.
  // The tree is virtual, so the next row may not be rendered yet: the list scrolls to it first. A held key's presses
  // that come meanwhile move on from that row, and only the newest one focuses.
  let walkingTo: number | undefined;
  // Focus goes back to a row's computer icon when the computer it opened closes. The list may have scrolled, so
  // the row is scrolled back in first; and a row shows its icons only on hover or focus, so its link takes focus
  // before the icon. With the icon gone, focus stays on the link.
  async function focusRowIcon(id: string, tapped = false) {
    const index = tree.findIndex(entry => entry.kind === "session" && entry.session.session === id);
    if (index >= 0) await sessionList?.reveal(index);
    const link = members?.querySelector<HTMLElement>(`a.member[data-key="${CSS.escape(id)}"]`);
    link?.focus({ focusVisible: !tapped });
    (members?.querySelector<HTMLElement>(`[data-watch="${CSS.escape(id)}"]`) ?? link ?? members)?.focus({ focusVisible: !tapped });
  }
  async function walkTree(event: KeyboardEvent & { currentTarget: HTMLElement }) {
    if (event.key !== "ArrowDown" && event.key !== "ArrowUp" || !members) return;
    event.preventDefault();
    const index = walkingTo ?? sessionRows.findIndex(entry => treeKey(entry) === event.currentTarget.dataset.key);
    const step = event.key === "ArrowDown" ? 1 : -1;
    let next = Math.max(0, Math.min(sessionRows.length - 1, index + step));
    if (sessionRows[next].kind === "heading") next = next ? next + step : index; // Nothing to focus on a heading.
    // The tree can change while the list scrolls, so the row is found again by its key, never by its old index.
    const key = treeKey(sessionRows[next]);
    const target = () => members?.querySelector<HTMLElement>(`[data-key="${CSS.escape(key)}"]`);
    walkingTo = next;
    if (!target()) await sessionList?.reveal(next);
    if (walkingTo !== next) return;
    walkingTo = undefined;
    target()?.focus();
  }
  let roomName = $derived(attention.rooms.get(room ?? "")?.name ?? "Room");
  // A session's line says what it does, from its one status (status.ts). A waiting one names what the owner must do;
  // a box no host takes for its room comes first, since its requests show in the feed and Requests too. A failed
  // session's line is the reason after "Failed", which the row draws; an idle one says why its pending box waits,
  // Starting while its box starts, Asleep while its box is stopped, else nothing. Its profile is the row's hover title.
  const status = (id: string) => {
    const broken = store?.boxFailures.get(id), cause = store?.causes.get(id), reason = store?.pendingReasons.get(id);
    switch (store?.status(id)) {
      case "waiting": return reason === "room-host" ? waits[reason] : store?.pendingQuestions(id).length ? "Needs your answer" : "Needs your approval";
      case "background": { const wait = store?.backgroundWaits.get(id); return wait ? `Waiting · ${waitingLabel(wait)}` : "Waiting"; }
      case "working": { const label = store?.activity.get(id); return label ? `Working · ${activityLabel(label)}` : "Working"; }
      case "failed": return broken ? boxReason(broken) : turnReason(cause);
      default: return reason ? waits[reason] : starting(id) ? store?.startLine(id) ?? "Starting" : store?.boxes.get(id) === "stopped" ? "Asleep" : "";
    }
  };
  // A row's line: its status, else the step the session is on.
  const rowLine = (id: string) => status(id) || currentStep(store?.todos.get(id)) || "";
  // A DM's header says the status word in every state, as the live line can be scrolled out of view; the live line and
  // About say what the session does. A failed session has no live line, so the header gives its reason.
  const stateWords = { waiting: "Needs you", failed: "Failed", working: "Working", background: "Waiting" };
  let shown = $derived(session ? store?.status(session) ?? "idle" : "idle");
  let word = $derived(session ? (shown === "idle" || shown === "background" ? status(session) : shown === "failed" ? `Failed · ${status(session)}` : stateWords[shown]) : "");
  // The right panel opens on About in a DM and on Sessions in a room, and remembers the last choice per conversation.
  const tabs = new SvelteMap<string, PanelTab>();
  // Below 761 px the sessions panel is hidden; a header button opens it over the feed.
  // Opening moves focus into the panel; closing returns it to the button if the panel held it.
  let panel = $state(false);
  // From 761 px the panel shows until the owner closes it, and this browser keeps the choice for every room.
  let tucked = $state(localStorage.getItem("dyna.sidebar") === "closed");
  // The session whose computer the owner watches: in a window over the app on every display, or full screen with control.
  // Each session's window keeps its place and size for the page view.
  let watching: string | undefined = $state();
  let computerFull = $state(false);
  let rect = $state({ x: window.innerWidth - 504, y: window.innerHeight - 420, w: 480, h: 300 });
  // A session's first window opens inside the feed's right edge, then where the owner left it.
  const places = new Map<string, Rect>();
  // The header's Computer button when it opened the view; focus goes back to it, as the row's icon has no place under About.
  let opener: HTMLElement | undefined;
  const centered = (box: DOMRect) => (box.left + box.right + 744) / 2;
  function watch(id: string, from?: HTMLElement) {
    if (watching === id) { computer?.focus(); return; }
    if (watching) places.set(watching, rect);
    const box = (section ? page : feed)?.getBoundingClientRect();
    const place = places.get(id);
    // Feed cards start at the feed's left; the Requests page centers its 744 px cards.
    if (place) rect = place;
    else if (box) rect = computerPlace(box.right, box.top + 16, section ? centered(box) : box.left + 680).rect;
    opener = from;
    computerFull = false;
    ran = false;
    watching = id;
  }
  // The view starts its computer, and closes when that computer stops, when the box is no longer ready, or when the room
  // changes, before the DOM updates, so it never streams again unasked. Focus that was in the view returns to the row's
  // button, or to the panel; below 761 px with the panel closed, it returns to the panel's toggle button.
  let ran = false;
  $effect.pre(() => {
    if (!watching) return;
    if (store?.boxes.get(watching) !== "ready" || (ran && !store.computers.has(watching))) void stopWatching();
    else if (store.computers.has(watching)) ran = true;
  });
  async function stopWatching(tapped = false) {
    const id = watching ?? "";
    if (watching) places.set(watching, rect);
    const held = members?.contains(document.activeElement) || computer?.contains(document.activeElement);
    watching = undefined;
    await tick();
    if (!held) return;
    if (opener?.isConnected) opener.focus({ focusVisible: !tapped });
    else if (!members?.getClientRects().length) { if (toggle?.isConnected) toggle.focus({ focusVisible: !tapped }); else roomMenu?.focus({ focusVisible: !tapped }); }
    else await focusRowIcon(id, tapped);
  }
  // A session's running background jobs while its box is ready. The dock's Jobs tool keeps every
  // session that ever had jobs, since a finished job's output stays in its box. In a DM it lists only that session.
  const jobs = (id: string) => store?.boxes.get(id) === "ready" ? store.shellJobs.get(id) ?? 0 : 0;
  const wide = new MediaQuery("min-width: 761px");
  let panelShown = $derived(wide.current ? !tucked : panel);
  // Below 641 px the rail is a drawer, as in Discord's phone app: the rooms on the left and the open room's pages beside
  // them. A pick closes it; the scrim and Escape close it and return focus to the menu button. A keyboard open or
  // close (Escape) shows the ring; a tap open focuses the dialog itself, and no ring follows a tap either way.
  const phone = new MediaQuery("max-width: 640px");
  // The full-screen computer covers everything else, so nothing behind it takes focus.
  let covered = $derived(!!watching && computerFull && !inSettings && section !== "instructions");
  let drawer = $state(false);
  let menuButton: HTMLButtonElement | undefined = $state();
  async function showDrawer(open: boolean, refocus = true, tapped = false) {
    drawer = open;
    await tick();
    if (open && tapped) rail?.focus({ focusVisible: false });
    else if (open) (rail?.querySelector<HTMLElement>(".pages [aria-current=page]") ?? rail?.querySelector<HTMLElement>(".pages a"))?.focus();
    else if (refocus) (inSettings ? settingsMenu : menuButton)?.focus({ focusVisible: !tapped });
  }
  $effect(() => { if (!phone.current) drawer = false; });
  // A room's open sheet closes on the way Home, and Home's own closes when its last active room leaves.
  $effect(() => { if (!room) panel = false; });
  // Before the DOM update, so showPanel still sees focus in the sheet that is about to leave.
  $effect.pre(() => { if (!room && panel) { if (wide.current) panel = false; else void showPanel(false); } });
  // On a phone the sessions panel is a bottom sheet that fits its content, up to about two thirds of the height (fix 1). Its handle drags it to
  // full height, or down to its first height and then closed; a tap toggles the height. The tree already puts what
  // needs the owner first and folds idle sessions.
  let sheetFull = $state(false), dragged = false;
  function drag(event: PointerEvent & { currentTarget: HTMLButtonElement }) {
    const start = event.clientY, handle = event.currentTarget;
    handle.setPointerCapture(event.pointerId);
    handle.onpointerup = up => {
      handle.onpointerup = null;
      const dy = up.clientY - start;
      dragged = Math.abs(dy) > 8;
      if (dy < -40) sheetFull = true;
      else if (dy > 60 && sheetFull) sheetFull = false;
      else if (dy > 60) void showPanel(false, true);
    };
  }
  let toggle: HTMLButtonElement | undefined = $state();
  // As the drawer does: after a tap, focus moves with no ring. Focus waits for the update, which takes inert off main
  // when a phone's sheet closes. A folder link opens the panel for now and doesn't change the kept choice.
  async function showPanel(open: boolean, tapped = false, { focus = true, keep = true }: { focus?: boolean; keep?: boolean } = {}) {
    const held = members?.contains(document.activeElement);
    if (!wide.current) panel = open;
    else {
      tucked = !open;
      if (keep) localStorage.setItem("dyna.sidebar", open ? "open" : "closed");
    }
    if (!open) sheetFull = false;
    await tick();
    if (!focus) return;
    // Home's strip leaves with its last active room, and then the menu button takes focus.
    if (open) members?.focus({ focusVisible: !tapped }); else if (held) { if (toggle?.isConnected) toggle.focus({ focusVisible: !tapped }); else if (session) roomMenu?.focus({ focusVisible: !tapped }); else menuButton?.focus({ focusVisible: !tapped }); }
  }
  let mentions = $derived.by(() => {
    if (session || !store?.sessions.size) return [];
    const size = store.sessions.size;
    const options = [...store.sessions.values()].filter(mentionable)
      .map(item => { const state = store?.status(item.session);
        return { name: mentionOf(item.name), root: !item.parent, status: state === "idle" ? "" : state === "failed" ? `Failed · ${status(item.session)}` : status(item.session) }; })
      .sort((a, b) => Number(b.root) - Number(a.root) || a.name.localeCompare(b.name));
    // Bare @ + Enter should always pick an individual, never broadcast.
    options.splice(options.filter(option => option.root).length, 0, { name: "everyone", root: false, status: size === 1 ? "1 open session" : `All ${size} open sessions` });
    options.unshift({ name: "council", root: false, status: "Whichever member is free" });
    // A member still called root has no mention of its own, and counts here.
    const members = [...store.sessions.values()].filter(item => !item.parent).length;
    if (members > 1) options.splice(1, 0, { name: "council-all", root: false, status: `All ${members} members` });
    // A paused room still gets a message that names it, but nobody there reads it until the room resumes.
    options.push(...[...reachable].sort(([a], [b]) => a.localeCompare(b))
      .map(([name, id]) => ({ name, root: false, room: true, status: attention.rooms.get(id)?.paused ? "Room · paused" : "Room" })));
    return options;
  });
  let title = $derived(lost ? "Not found" : !room ? "Home" : session ? store?.names.get(session) ?? "Session" : roomName);
  // Each fact shows once: profile, state and trouble live on the session's row. A closed session has no row.
  let closed = $derived(!!session && !!store?.ready && !store.sessions.has(session));
  // A closed session keeps its history to read, with no composer. One with no history at all never existed.
  let missing = $derived(closed && !!(session ? thread : view)?.empty());
  // Drive the shell from page state: a :has() on a changing thread can restyle every descendant on each new message.
  let instructionsStore = $derived(section === "instructions" && !firstRoom && !unavailable ? store : undefined);
  let selectedTab = $derived(panelTab(tabs, key, !!session && !closed));
  let about = $derived(selectedTab === "about");
  // room.list gives the feed's read position. Opening a session's DM shows the owner its failure, which clears the mark.
  // This device was revoked while its page stayed open.
  let revoked = $state(false);
  onMount(() => {
    const ended = () => { revoked = true; };
    const renewal = (event: Event) => {
      const state = (event as CustomEvent<string>).detail;
      if (state === "ended") revoked = true;
      else if (state === "ready" && blocked === "sign-in-unavailable") { blocked = undefined; connect(); }
    };
    window.addEventListener("connect-renewal", renewal);
    window.addEventListener("connect-ended", ended);
    return () => { window.removeEventListener("connect-ended", ended); window.removeEventListener("connect-renewal", renewal); };
  });
  let signedOut = $derived(revoked || blocked === "signed-out" || unavailable === "signed-out");
  // Inside Settings the drawer lists rooms, as its room pages act on a view that Settings covers.
  let pagesRoom = $derived(inSettings ? undefined : room);
  $effect(() => { const read = attention.rooms.get(room ?? "")?.lastRead; if (store && read) store.noteRead({ kind: "feed" }, read); });
  // Only opening counts: a failure that arrives while the DM is open clears once its row is on screen.
  $effect(() => {
    const open = session, current = store;
    if (open && current?.ready) untrack(() => { if (current.unseen(open)) current.see({ kind: "dm", session: open }, current.failed.get(open) ?? 0); });
  });
  // The tab names the page only. Counts stay out: a count in the title would act as an unread badge (spec 5.13).
  // An open Instructions or Requests section names the tab too. Settings names its own open pane, so this effect leaves Settings alone.
  const sectionNames: Record<string, string> = { instructions: "Instructions", requests: "Requests", "new-session": "New session", "new-room": "New room" };
  let tabTitle = $derived(sectionNames[section ?? ""] ? `${title} · ${sectionNames[section ?? ""]}` : title);
  $effect(() => { if (!inSettings) document.title = `${tabTitle} · Dyna`; });
</script>


{#snippet intro(history: boolean)}
  <!-- A DM with history needs only the one muted line. -->
  {#if session}<RoomIntro kind="session" compact={history} name={title} line={`This is the start of your direct messages with ${title}.`} />
  {:else}{@const created = attention.rooms.get(room ?? "")?.created}
    <RoomIntro kind="room" name={roomName} label={initials.get(roomName)} line={`This is the beginning of #${roomName}.${created ? ` It started ${new Date(created).toLocaleDateString([], { month: "long", day: "numeric", year: "numeric" })}.` : ""}`} />{/if}
{/snippet}

{#snippet computerView(id: string)}
  {@const to = `${room}/${id}`}
  <!-- Another session's view is a new view, so the old one runs its cleanup and drops its stream. Full screen, the
       chat bar is the session's DM composer, with the same draft as its page. -->
  {#key id}<ComputerView session={id} name={store?.names.get(id) ?? "Session"} activity={store?.activity.get(id)}
    bind:full={computerFull} bind:rect bind:element={computer} start={() => call("computer.start", { session: id }).then(() => undefined)}
    onfit={(ratio, chrome) => { if (!places.has(id)) places.set(id, rect = fitted(rect, ratio, chrome, (feed?.getBoundingClientRect().bottom ?? window.innerHeight) - 16)); }}
    onclose={tapped => void stopWatching(tapped)}>
    {#snippet chat()}{#if attention.can("operate")}<Composer bind:value={() => savedDrafts.draft(to, drafts[to]),text => { editDraft(to, text); }} onsend={() => send(id)} commandContext={commandContext(id)} thread
      placeholder={"Message " + (store?.names.get(id) ?? "Session")} quote={quotes[to]} onundo={() => {}} onunquote={() => { quotes[to] = undefined; }} files={files(to)} stop={stopOf(id)} />{/if}{/snippet}
  </ComputerView>{/key}
{/snippet}

<svelte:window onkeydown={cycle} onclickcapture={dismissRequests} onfocusin={formEvent} oninput={formEvent} onpagehide={() => savedDrafts.flush()} />
{#if palette}<Palette {rooms} {room} admin={attention.can("admin")} search={searchPosts} onclose={closePalette} onopen={paletteOpen} />{/if}
<ConfirmHost />
{#snippet sheetHandle(of: string)}
  <button type="button" class="handle" aria-label={sheetFull ? `Shrink the ${of} sheet` : `Expand the ${of} sheet`}
    onpointerdown={drag} onclick={() => { if (!dragged) sheetFull = !sheetFull; dragged = false; }}></button>
{/snippet}


{#if signedOut}<ConnectScreen code={pairCode} />
{:else}<div class="shell" {@attach pinPage} data-app-ready={roomsLoaded && (!room || !!store?.ready)} class:open={room} class:drawer class:tucked={room && (!!instructionsStore || (wide.current && tucked))} class:settings={inSettings}>
  <aside class="rail" aria-label="Rooms" tabindex="-1" bind:this={rail} inert={(phone.current && !drawer) || !!graphRun} role={drawer ? "dialog" : undefined} aria-modal={drawer || undefined}
    onclick={event => { if (drawer && event.target instanceof Element && event.target.closest("a, button")) void showDrawer(false, false); }}>
    <nav aria-label="Rooms"><a class="home" href="/" onclick={navigate} aria-current={room || inSettings ? undefined : "page"} aria-label="Home" title="Home"><Icon name="home" /></a>
      <!-- A room with requests, or with sessions whose box waits for a host that takes the room, waits for the owner and
           gets an amber dot on its corner, with no number (spec 5.13). A room with a failed session gets a red one
           instead, in the priority order of status.ts. -->
      {#each shownRooms as item (item.id)}{@const waiting = attention.asks(item.id)}{@const hostless = attention.hostless.get(item.id)?.size ?? 0}{@const failing = attention.failing(item.id)}
      <a href={"/r/" + encodeURIComponent(item.id)} onclick={navigate} oncontextmenu={event => roomContext(event, item.id)} aria-current={room === item.id && !inSettings ? "page" : undefined}
        aria-label={[item.name, failing && `${count(failing, "session")} failed`, waiting && `${count(waiting, "request")} waiting`, hostless && `${count(hostless, "session")} waiting for a host`].filter(Boolean).join(", ")} title={item.name}>
        <Avatar kind="room" name={item.name} label={initials.get(item.name)} size={40} />{#if failing}<StatusPill tone="failed" label="Failed" dot />{:else if waiting || hostless}<StatusPill tone="warning" label="Waiting" dot />{/if}</a>
    {/each}<button type="button" class="tool" title="Create a room" aria-label="Create a room" onclick={() => openNew("room")}><Icon name="plus" /></button></nav>
    <footer><a class="gear" href="/settings" onclick={navigate} aria-current={inSettings ? "page" : undefined} aria-label="Settings" title="Settings"><Icon name="gear" size={20} /></a></footer>
    <!-- The drawer's second column: the open room's pages, or on Home every room by name. Counts are muted; only Requests
         uses the warning tone. -->
    {#if phone.current}<nav class="pages" aria-label={pagesRoom ? `${roomName} pages` : "Rooms by name"}><strong>{pagesRoom ? roomName : "Home"}</strong>
      {#if pagesRoom}
        <a href={"/r/" + encodeURIComponent(pagesRoom)} onclick={navigate} aria-current={!session && !section ? "page" : undefined}><Icon name="chat" />Chat</a>
        {#if store && !unavailable}
          <button type="button" aria-pressed={section === "requests"} onclick={() => { section = "requests"; }}><Icon name="inbox" />Requests
            {#if store.waiting}<StatusPill tone="warning" label="Waiting" count={store.waiting} />{/if}</button>
          <button type="button" onclick={event => void showPanel(true, event.detail > 0)}><Icon name="people" />Sessions<span class="count">{store.members.length}</span></button>
          {#if attention.can("admin")}<button type="button" aria-pressed={section === "instructions"} onclick={openInstructions}><Icon name="file" />Instructions</button>{/if}
          {#if attention.can("operate")}<button type="button" onclick={pause}><Icon name="pause" />{paused ? "Resume room" : "Pause room"}</button>{/if}
        {/if}
      {:else}
        {#each shownRooms as item (item.id)}{@const waiting = attention.asks(item.id)}
          <a href={"/r/" + encodeURIComponent(item.id)} onclick={navigate}><Avatar kind="room" name={item.name} label={initials.get(item.name)} size={28} />{item.name}
            {#if waiting}<StatusPill tone="warning" label="Waiting" count={waiting} />{/if}</a>
        {/each}
      {/if}</nav>{/if}
  </aside>
  {#if drawer || (panel && phone.current)}<button type="button" class="scrim" tabindex="-1" aria-label={drawer ? "Close the menu" : room ? "Close the sessions" : "Close the active rooms"}
    onclick={() => void (drawer ? showDrawer(false, true, true) : showPanel(false, true))}></button>{/if}
  <main class:session-main={!!session} bind:clientWidth={mainWidth} bind:clientHeight={mainHeight} class:header-tight={mainWidth <= 1000} class:header-narrow={mainWidth <= 600} class:dropping ondragover={dragOver} ondragleave={dragLeave} ondrop={drop} inert={drawer || (panel && phone.current) || covered || inSettings || !!graphRun}>
    {#if dropping}<p class="drop-label">Drop files to attach</p>{/if}
    {#if (section === "new-room" || firstRoom)}<NewRoom {rooms} first={firstRoom} onclose={() => void closeSection()} oncreated={id => { void attention.created(id).then(() => { firstRoom = false; openLocation(id); }); }} />
    {:else if section === "new-session" && room && store && store.ready}<NewSession {room} {roomName} sessions={store.members} onclose={() => void closeSection()} onstarted={(id, brief) => { startingBriefs[id] = brief; openLocation(room!, id); }} />
    {:else if room && instructionsStore}<Instructions {room} {roomName} rooms={rooms.length} sessions={instructionsStore.sessions.size} onclose={() => void closeSection()} />
    {:else}
    <header class="bar" class:session-bar={!!session}>{#if room && session && phone.current}<a class="menu-toggle" href={"/r/" + encodeURIComponent(room)} aria-label={`Back to ${roomName}`} title={`Back to ${roomName}`}
        onclick={event => { const tapped = event.detail > 0; navigate(event); void tick().then(() => menuButton?.focus({ focusVisible: !tapped })); }}><Icon name="back" /></a>
      {:else}<button type="button" class="menu-toggle" bind:this={menuButton} aria-label="Rooms and pages" title="Rooms and pages" aria-expanded={drawer}
        onclick={event => void showDrawer(true, true, event.detail > 0)}><Icon name="menu" /></button>{/if}
      {#if room && session}<a class="crumb" href={"/r/" + encodeURIComponent(room)} onclick={navigate}>{roomName}</a><span class="count">/</span>
      {:else if room}<span class="hash"><Icon name="room" /></span>{/if}
      {#if session && !closed}<Avatar kind="session" name={title} size={24} />{/if}
      <span class="heading"><strong title={title}>{title}</strong>
        {#if closed && !missing}<span class="count">closed</span>{:else if word && !missing}<span class="count word" class:asks={shown === "waiting"} title={word === "Asleep" ? "Wakes on your next message" : word}>{word}</span>{/if}
        {#if store?.ready && !session}<span class="count narrow">{count(store.members.length, "session")}</span>{/if}</span>
      {#if store && !unavailable}
        {#if !session}{#key room}<FeedDepthControl phone={phone.current} value={feedDepth} onchange={chooseDepth} {commentary} oncommentary={chooseCommentary} tight={mainWidth <= 700} />{/key}{/if}
        <span class="session-spacer"></span>
        {#if room}<VoiceWidget {room} name={roomName} {composer} />{/if}
        {#if session && !closed && attention.can("computers") && store.boxes.get(session) === "ready"}<button type="button" class="tool" aria-label="Computer" title={watching === session ? "Show this session's computer" : "Open this session's computer"} aria-pressed={watching === session} onclick={event => watch(session, event.currentTarget)}><Icon name="monitor" /></button>{/if}
        {#key session}<HeaderActions {store} {session} {attention} {closed} phone={phone.current} {paused} panelShown={panelShown} requestsOpen={section === "requests"}
          bind:roomMenu bind:requestsButton bind:toggle
          onpause={pause} oninstructions={openInstructions} onrequests={() => { section = section === "requests" ? undefined : "requests"; }} onpanel={tapped => void showPanel(!panelShown, tapped)}
          oncomputer={() => watch(session!)} />{/key}
      {/if}</header>
    {#if routeNotice}<div class="route-notice"><Icon name="globe" size={18} /><span><strong>Moved to {routeNotice}</strong>{moveData.has("old") ? `: ${moveData.get("old")} stopped answering for 20 seconds.` : `, a nearer route to ${moveData.get("name") || "this machine"}. Same session, same room.`}</span><button type="button" aria-label="Dismiss route notice" onclick={() => { routeNotice = ""; sessionStorage.removeItem("dyna-connect-move"); }}>✕</button></div>{/if}
    {#if reloadPending}<p class="reload-notice" role="status">Dyna updated. Reload to use the new version. <button type="button" onclick={() => location.reload()}>Reload</button></p>{/if}
    {#if reconnecting}<p class="reconnect-notice" role="status">Reconnecting to Dyna…</p>
    {:else if restart}
      <div class="engine-restart" role="status">
        <Icon name="history" size={20} />
        <div><strong>Dyna engine restarted</strong>
          <span><time datetime={restart.at}>{new Date(restart.at).toLocaleTimeString()}</time> · {restart.downMillis == null ? "Downtime unknown" : `Down for ${restart.downMillis === 0 ? "<1ms" : formatTimelineDuration(restart.downMillis)}`}</span>
        </div>
        <button type="button" aria-label="Dismiss restart notice" onclick={dismissRestart}><Icon name="close" /></button>
      </div>
    {/if}
    {#if section === "requests" && store && !unavailable}<RequestsPanel bind:element={page} {store} {session} admin={attention.can("admin")} operate={attention.can("operate")} anchor={requestsButton} onclose={() => void closeSection()} />{/if}
    <div class="feed" class:missing>
      {#if blocked}<Blocked kind={(blocked === "sign-in-unavailable" || blocked === "renew-wait") ? blocked : "unreachable"} onretry={connect} />
      {:else if lost === "room"}<Blocked kind="no-room" back={{ href: "/", label: "Go to Home" }} {navigate} />
      {:else if lost === "page"}<Blocked kind="no-page" back={{ href: "/", label: "Go to Home" }} {navigate} />
      {:else if !room}<Home {attention} {initials} loaded={roomsLoaded} {navigate} onrequests={() => { section = "requests"; }} covered={inSettings} />
      {:else if unavailable === "unreachable" || unavailable === "sign-in-unavailable" || unavailable === "renew-wait"}<Blocked kind={unavailable} onretry={reopen} />
      {:else if store && !unavailable}
        {#if session}{#key session}<SessionThread bind:this={thread} {store} {hasRoom} {session} {roomName} {navigate} admin={attention.can("admin")} operate={attention.can("operate")} startingBrief={startingBriefs[session]} unsent={unsent[key] ?? []} onunsent={keep} onsettled={settle} onpostlocation={(room, seq) => openLocation(room, undefined, seq)} />{/key}{:else}{#key key}<Feed bind:this={view} depth={{ mode: feedDepth, depths, commentary }} {store} {hasRoom} roomName={id => attention.rooms.get(id)?.name} {home} {navigate} admin={attention.can("admin")} operate={attention.can("operate") && !closed} waiting={quotes[key]} target={jumpSeq} ontarget={() => jumpSeq = undefined} bind:element={feed} {intro} unsent={unsent[key] ?? []} onunsent={keep} onsettled={settle}
          onforward={forward} onclosed={() => composer?.focus()} onjobs={item => void jobsTool?.show(item)}
          />{/key}{/if}
        <!-- The open thread or feed stays mounted behind the error, as it tells the page the session has no history. -->
        {#if missing && room}<Blocked kind="no-session" back={{ href: "/r/" + encodeURIComponent(room), label: `Back to ${roomName}` }} {navigate} />{/if}
      {:else}<p class="empty">This room is not available. <button type="button" class="retry" onclick={reopen}>Try again</button></p>{/if}
    </div>
    {#if room && !unavailable && !closed}
      {#if question && !session && section !== "requests"}<button type="button" class="asked" onclick={() => { section = "requests"; }}>
        <span><strong>{store?.names.get(question.session) ?? "A closed session"}</strong> asks: {question.text.replace(/\*\*|`/g, "")}</span>
        {#if questions.length > 1}<span class="more">+{questions.length - 1} more</span>{/if}<span class="answer">{attention.can("operate") ? "Answer" : "View"}</span></button>{/if}
      {#if deleting}<p class="paused" role="status"><span>This room is being deleted.</span></p>
      {:else if paused || pauseFailed === room}<p class="paused" role="status"><span>{pauseFailed === room ? "The room did not change." : "Room paused. No session starts a new turn."}</span>
        {#if attention.can("operate")}<button type="button" class="retry" onclick={pause}>{pauseFailed === room ? "Try again" : "Resume"}</button>{/if}</p>{/if}
      {#if attention.can("operate")}<Composer bind:this={composerBox} bind:element={composer} bind:value={() => savedDrafts.draft(key, drafts[key]),text => { editDraft(key, text); clearReplacement(); }} onsend={() => send()} commandContext={commandContext()} thread={!!session} placeholder={"Message " + title} host={attention.host()}
        quote={quotes[key]} replacement={replaced[key]} onundo={() => { quotes[key] = undoForward({ quote: quotes[key], previous: replaced[key] }).quote; clearReplacement(); }} onunquote={() => { quotes[key] = undefined; clearReplacement(); }} sessions={mentions} files={files(key)} {stop} />
      {:else}<p class="readonly" role="status">This device can read the room but not post in it.</p>{/if}
    {/if}
    {/if}
    <div class="terminal-holder" hidden={section === "instructions"}>
      <TermDock bind:this={terminals} bind:element={dock} {mainHeight} onempty={() => composer?.focus()} phone={phone.current} homePicker={!room && attention.can("terminal")} />
      {#if store && !unavailable && !missing}{#key key}
        <!-- The work bar belongs to the conversation. Only open outputs and shells travel with the floating window. -->
        <section class="work" aria-label="Work" tabindex="-1" bind:this={work}>
          <RunStrip {store} {session} onopen={openRun} />
          <JobsTool bind:this={jobsTool} {store} {session} phone={phone.current} onopen={(item, job) => terminals?.openJob(item, job)} />
          {#if attention.can("terminal")}
            <TerminalTool sessions={[...store.sessions.values()].filter(item => store?.boxes.get(item.session) === "ready").map(item => ({ id: item.session, name: item.name }))}
              current={closed ? undefined : session} active={!!session && !!terminals?.hasShell(session)} onshell={item => terminals?.shell(item.id, item.name)}
              onnew={(target, label) => terminals?.newShell(target, label)} />
          {/if}
        </section>
      {/key}{/if}
    </div>
  </main>
  {#if fileRequest && room}{#key fileRequest}
    <FileBrowser request={fileRequest} {room} onclose={() => fileRequest = undefined} onjump={graphRun ? undefined : key => { if (session) thread?.jumpMedia(key); else view?.jumpMedia(key); }} />
  {/key}{/if}
  {#if room}
    <aside class="members" id="sessions" class:shown={panel} class:full={sheetFull} aria-label="Sessions" tabindex="-1" role={panel && phone.current && !covered ? "dialog" : undefined} aria-modal={(panel && phone.current && !covered) || undefined} bind:this={members} inert={drawer || covered || inSettings || !!graphRun}>
      {#if phone.current}{@render sheetHandle("sessions")}{/if}
      <header class="bar tabs" aria-label="Panel tabs">
        <button type="button" aria-pressed={selectedTab === "sessions"} onclick={() => tabs.set(key, "sessions")}>Sessions{#if !session && store?.ready}{" "}<span class="count">{store.members.length}</span>{/if}</button>
        {#if session && !closed}<button type="button" aria-pressed={about} onclick={() => tabs.set(key, "about")}>About</button>{/if}
        <button type="button" aria-pressed={selectedTab === "files"} onclick={() => tabs.set(key, "files")}>Files</button>
      </header>
      <!-- A long tree renders only its visible rows, through the feed's shared list (spec: long lists are virtual). -->
      {#if selectedTab === "files"}{#key room}<FilesTree {room} target={folderTarget?.conversation === key ? folderTarget : undefined} onopen={preview => fileRequest = preview} />{/key}
      {:else if about && session && store}<AboutPanel {store} room={room} {session} switchable={attention.can("operate")} shown={panelShown} navigate={openSession} onclosed={() => openLocation(room!)} />
      {:else if store?.ready}
      {#if !tree.length}<p class="hint">No sessions yet.</p>{/if}
      {#snippet lines(guides: boolean[], stem = false)}{#each guides as on, level (level)}<span class="guide" class:on class:turn={level === guides.length - 1} style:left="{48 + level * 24}px"></span>{/each}{#if stem}<span class="guide stem" style:left="{48 + guides.length * 24}px"></span>{/if}{/snippet}
      <div class="tree"><VirtualList bind:this={sessionList} items={sessionRows} key={treeKey}
        label="Session list" role="group" align="top" estimate={48}>
        {#snippet row(entry: SessionListRow)}
        {#if entry.kind === "new-session"}<button type="button" class="new-session" data-key={treeKey(entry)} onkeydown={walkTree}
          onclick={() => openNew("session")}><Icon name="plus" size={14} />New session</button>
        {:else if entry.kind === "heading"}<p class="group">{entry.label}{#if entry.note}<span>{entry.note}</span>{/if}</p>
        {:else if entry.kind === "idle"}<button type="button" class="idle" data-key={treeKey(entry)} aria-expanded={entry.open} style:padding-left="{6 + entry.depth * 24}px" onkeydown={walkTree}
          onclick={() => { if (!openIdle.delete(entry.key)) openIdle.add(entry.key); }}>{@render lines(entry.guides)}<Icon name="chevron" size={12} />{entry.key === "crew" ? `${entry.count} resting` : count(entry.count, "idle session")}</button>
        {:else}{@const { session: item, depth, parent, hidden, state, dot, mark, guides, stem } = entry}
        <div class="row">{@render lines(guides, stem)}{#if parent}<button type="button" class="fold" aria-expanded={!hidden} style:left="{6 + depth * 24}px"
          aria-label={hidden ? `Show ${count(hidden, "session")} under ${item.name}` : `Hide the sessions under ${item.name}`}
          title={hidden ? `${count(hidden, "session")} folded` : "Fold"} onclick={() => { if (!folded.delete(item.session)) folded.add(item.session); }}
          onkeydown={event => fold(event, item.session)}><Icon name="chevron" size={12} />{#if hidden}<span>{hidden}</span>{/if}</button>{/if}
        <!-- Reserve about 7 px per hidden-count digit beside the chevron. -->
        {#if renaming === item.session}<div class="renaming" style:padding-left="{34 + depth * 24}px"><RenameSession rows={sessionRows} session={item.session} name={item.name}
          others={[...store.sessions.values()].filter(other => other.session !== item.session).map(other => other.name)} onclose={refocus => void stopRenaming(refocus)} /></div>
        {:else}<a class="member" data-key={item.session} href={`/r/${encodeURIComponent(room)}/s/${encodeURIComponent(item.session)}`}
          onclick={openSession} oncontextmenu={event => act(event, item.session, new DOMRect(event.clientX, event.clientY), "start")}
          onkeydown={event => { void walkTree(event); if (parent) fold(event, item.session); }}
          aria-current={session === item.session ? "page" : undefined} title={item.profile} style:padding-left="{34 + depth * 24 + (hidden ? String(hidden).length * 7 : 0)}px">
          <SessionRow name={item.name} {state} {dot} line={rowLine(item.session)} {mark} progress={progress(store?.todos.get(item.session))} /></a>
          {#if jobs(item.session)}<button type="button" class="watch" aria-label={`${item.name}'s background jobs, ${jobs(item.session)} running`}
            title={`${item.name}'s background jobs, ${jobs(item.session)} running`} onclick={async event => { if (!wide.current) await showPanel(false, event.detail > 0); void jobsTool?.show(item.session); }}><Icon name="terminal" /></button>{/if}
          {#if attention.can("computers") && store?.computers.has(item.session)}<button type="button" class="watch" class:open={watching === item.session} data-watch={item.session} aria-label={`Watch ${item.name}'s computer`}
            title={`Watch ${item.name}'s computer`} onclick={() => watch(item.session)}><Icon name="monitor" /></button>{/if}
          {#if attention.can("operate")}<button type="button" class="watch" class:open={acting?.session === item.session} aria-haspopup="menu" aria-expanded={acting?.session === item.session}
            aria-label={`Actions for ${item.name}`} title="Actions" onclick={event => act(event, item.session, event.currentTarget.getBoundingClientRect(), "end")}><Icon name="more" /></button>{/if}{/if}</div>{/if}
        {/snippet}</VirtualList></div>
      {/if}
      {#if acting && store}{#key acting}<SessionActions {store} {...acting} onclose={stopActing} onrename={() => { renaming = acting?.session; stopActing(false); }}
        onclosed={ids => { stopActing(false); if (session && ids.includes(session)) openLocation(room!); }} />{/key}{/if}
      <!-- The foot polls hosts, so it mounts only while the panel shows; a phone's closed panel polls nothing. -->
      {#if panelShown}<HostFoot {navigate} />{/if}
    </aside>
    {#if watching && !inSettings && section !== "instructions"}{@render computerView(watching)}{/if}
  {/if}
  {#if graphRun && store}{#key graphRun}<RunGraph {store} run={graphRun} operate={attention.can("operate")} terminal={attention.can("terminal")} onclose={closeGraph} />{/key}{/if}
  {#if inSettings}<Settings {path} phone={phone.current} counts={paneCounts(roomsLoaded ? rooms : undefined)} rooms={roomsLoaded ? rooms : undefined} operate={attention.can("operate")} {navigate} moved={follow} onmenu={event => void showDrawer(true, true, event.detail > 0)} signedout={() => { revoked = true; }} thishost={host => attention.setHost(host)} bind:element={settings} bind:menu={settingsMenu} />{/if}
</div>{/if}

<style>
  .route-notice { display: flex; align-items: center; gap: 10px; padding: 8px 16px; color: var(--muted); font-size: 12.5px; border-bottom: 1px solid var(--line); }
  .route-notice span { flex: 1; } .route-notice strong { color: var(--text); }
  .route-notice button { border: 0; background: none; color: inherit; cursor: pointer; }
  .engine-restart { display: flex; align-items: center; gap: 10px; background: color-mix(in srgb, var(--attention) 10%, var(--bg));
    color: var(--attention); padding: 4px 8px 4px 16px; border-bottom: 1px solid color-mix(in srgb, var(--attention) 24%, transparent); }
  .engine-restart div { display: flex; flex-wrap: wrap; align-items: baseline; gap: 0 12px; padding: 3px 0; }
  .engine-restart span { color: var(--text); font-size: 14px; font-variant-numeric: tabular-nums; }
  .engine-restart button { display: grid; place-items: center; flex: none; margin-left: auto; width: 36px; height: 36px;
    border: none; border-radius: 6px; background: none; color: var(--text); cursor: pointer; }
  .engine-restart button:hover { background: var(--hover); }
  .reconnect-notice { margin: 0; padding: 7px 16px; color: var(--muted); border-bottom: 1px solid var(--line); font-size: 13px; }
  .reload-notice { margin: 0; padding: 7px 16px; color: var(--muted); border-bottom: 1px solid var(--line); font-size: 13px; }
  .reload-notice button { margin-left: 4px; padding: 8px 4px; border: 0; background: none; color: inherit; font: inherit; text-decoration: underline; cursor: pointer; }
  /* Two-line rows around the 28 px avatar, as in the chosen mockup: the name, then what the session does. */
  a.member { min-height: 48px; color: var(--text); text-decoration: none; }
  /* The header's face rings its dot in the header's color. */
  main > header { --ring: var(--bg); }
  .feed.missing > :global(:not(.blocked)) { display: none; }
  .tabs { gap: 4px; }
  .tabs button { padding: 4px 10px; border: 0; border-radius: 6px; background: none; color: var(--muted); font: inherit; font-size: 13px; font-weight: 500; cursor: pointer; }
  .tabs button:hover { background: var(--hover); color: var(--text); }
  .tabs button[aria-pressed="true"] { background: var(--selected); color: var(--text); }
  .session-spacer { flex: 1; }
  .session-bar .tool { border: 0; padding: 0 7px; color: var(--muted); }
  .tool { display: flex; align-items: center; gap: 6px; height: 28px; padding: 0 10px; border: 1px solid var(--line); border-radius: 6px; background: none; color: var(--text); font: inherit; font-size: 13px; font-weight: 500; cursor: pointer; }
  .tool:hover { background: var(--hover); }
  .tool[aria-pressed="true"] { background: var(--selected); }
  /* The session's name gets the crumb's width: the rail or a phone's back arrow leads to the room. */
  @media (max-width: 760px) { .crumb, .crumb + .count { display: none; } }
  @media (max-width: 760px) { main .tool { justify-content: center; width: 40px; height: 40px; padding: 0; border: 0; } }
  main { position: relative; }
  /* A dashed accent outline marks the column that takes a dropped file; a muted label names the action. */
  main.dropping { outline: 2px dashed var(--focus); outline-offset: -8px; border-radius: 8px; }
  .drop-label { position: absolute; inset: 8px; z-index: 1; display: grid; place-items: center; margin: 0; border-radius: 8px; background: color-mix(in srgb, var(--bg) 85%, transparent); color: var(--muted); font-size: 14px; pointer-events: none; }
  main.session-main { container: session-header / inline-size; }
  .terminal-holder:not([hidden]) { display: contents; }
  .work { position: relative; container: work / inline-size; flex: none; display: flex; align-items: center; padding: 3px 8px; gap: 2px; border-top: 1px solid var(--line); }
  .work :global(.work-action) { display: flex; flex: none; align-items: center; justify-content: center; gap: 6px; height: 28px; padding: 0 8px; border: 0; border-radius: 6px;
    background: none; color: var(--muted); font: inherit; font-size: 13px; font-weight: 500; cursor: pointer; }
  .work :global(.work-action.live) { color: var(--text); }
  .work :global(.work-action:is(:hover, :focus-visible, [aria-expanded="true"])) { color: var(--text); background: var(--selected); }
  @container work (max-width: 560px) {
    .work :global(.work-action .caption) { display: none; }
    .work :global(.work-action) { min-width: 36px; }
  }
  @media (max-width: 640px), (hover: none) {
    .work { padding: 0 4px; gap: 0; }
    .work :global(.work-action) { height: 44px; min-width: 40px; }
  }
  :where(main.header-tight) .tool { justify-content: center; width: 28px; padding: 0; }
  /* One quiet line above the composer; only its Resume acts. */
  .paused { flex: none; display: flex; gap: 6px; height: 20px; margin: 0 0 4px; padding: 0 16px 0 30px; color: var(--muted); font-size: 12.5px; line-height: 20px; white-space: nowrap; }
  .asked { flex: none; display: flex; align-items: center; gap: 8px; min-width: 0; margin: 0 24px 6px; padding: 6px 12px; border: 0; border-left: 2px solid var(--attention-fill); border-radius: 6px; background: var(--raised); color: var(--muted); font: inherit; font-size: 13px; text-align: left; cursor: pointer; }
  .asked:hover { background: var(--hover); color: var(--text); }
  .asked:focus-visible { outline: 2px solid var(--focus); outline-offset: 2px; }
  .asked span:first-child { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .asked strong { color: var(--text); font-weight: 600; }
  .asked .more, .asked .answer { flex: none; }
  .asked .answer { color: var(--focus); font-weight: 500; }
  @media (max-width: 640px) { .asked { margin: 0 16px 6px; min-height: 40px; } }
  .paused span { min-width: 0; overflow: hidden; text-overflow: ellipsis; }
  .paused button { flex: none; }
  .readonly { flex: none; margin: 0; padding: 12px 16px 14px 30px; color: var(--muted); font-size: 12.5px; }
  .shell.open.tucked { grid-template-columns: 64px 1fr; }
  .shell.open.tucked > aside.members { display: none; }
  @media (max-width: 640px) { .shell.open.tucked { grid-template-columns: minmax(0, 1fr); } }
  .narrow, .menu-toggle { display: none; }
  @media (max-width: 760px) { .narrow { display: inline; } }
  .heading { display: contents; }
  /* The header has one line, and a failed session's word is a sentence, so the word gives way and the title stays whole. */
  .word { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .word.asks { color: var(--attention); }
  .heading strong { flex: 0 1 auto; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  @media (min-width: 641px) {
    .word { flex: 1 1 0; }
    /* The title keeps its own width, so the word sits right after it; only a very long title truncates. */
    .session-bar .heading strong { flex: none; max-width: 50%; }
  }
  .crumb { flex: none; max-width: 25%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  @container session-header (max-width: 500px) { .session-bar .crumb, .session-bar .crumb + .count { display: none; } }
  /* A narrow DM beside the sessions panel, as on a tablet, puts the status under the name, as a phone does, so it
     reads whole instead of as a stub. */
  @container session-header (min-width: 0) and (max-width: 560px) {
    .session-bar .heading { display: flex; flex: 1; flex-direction: column; min-width: 0; line-height: 1.25; }
    .session-bar .heading strong { max-width: none; }
    .session-bar .heading .count { font-size: 12.5px; }
    .session-bar .heading .word { flex: none; }
    .session-bar .session-spacer { display: none; }
  }
  .hash { display: inline-flex; align-items: center; }
  /* A phone's header: the menu button, the title over its muted counts, Requests only while something waits (40 px
     targets), and the Sessions button with its count. */
  @media (max-width: 640px) {
    .menu-toggle { display: grid; place-items: center; flex: none; width: 40px; height: 40px; margin-left: -10px; padding: 0; border: 0; border-radius: 8px;
      background: none; color: var(--muted); text-decoration: none; cursor: pointer; }
    /* Touch screens keep :hover after a tap, so the wash waits for a real pointer. */
    @media (hover: hover) { .menu-toggle:hover { background: var(--hover); color: var(--text); } }
    .hash { display: none; }
    .session-spacer { display: none; }
    .session-bar .tool { display: none; }
    .heading { display: flex; flex: 1; flex-direction: column; min-width: 0; line-height: 1.25; }
    .heading .count { font-size: 12.5px; }
    /* Sessions already has its count; leave room for the feed filter on a phone. */
    .heading .narrow { display: none; }
    /* The controls' own touch areas space them, so the name gets the rest. */
    main > header:not(.session-bar) { gap: 0; padding: 0 8px 0 16px; }
    /* The header keeps its width for the room's name: the faces and the count already say who works. */
    .scrim { position: fixed; inset: 0; z-index: 2; padding: 0; border: 0; background: var(--scrim); }
  }
  .handle { display: none; }
  @media (max-width: 640px) {
    aside.members:not(.full) .tree { flex: 0 1 auto; display: flex; flex-direction: column; }
    .handle { all: unset; position: relative; display: block; width: 100%; height: 22px; flex: none; cursor: grab; touch-action: none; }
    .handle::before { content: ""; position: absolute; left: calc(50% - 18px); top: 9px; width: 36px; height: 4px; border-radius: 2px; background: color-mix(in srgb, var(--muted) 45%, transparent); }
    .handle:focus-visible { outline: 2px solid var(--focus); outline-offset: -2px; }
    aside.members > header { border-bottom: 0; }
  }
  .pages { grid-column: 2; grid-row: 1 / 3; display: flex; flex-direction: column; gap: 2px; min-width: 0; padding: 12px 8px; border-left: 1px solid var(--line); overflow-y: auto; }
  .pages strong { padding: 6px 10px 10px; font-size: 16px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .pages a, .pages button { all: unset; box-sizing: border-box; display: flex; align-items: center; gap: 10px; min-height: 44px; padding: 0 10px; border-radius: 8px;
    color: var(--muted); font-size: 15px; cursor: pointer; }
  @media (hover: hover) { .pages a:hover, .pages button:hover { background: var(--hover); box-shadow: none; color: var(--text); } }
  .pages a[aria-current="page"], .pages button[aria-pressed="true"] { background: var(--selected); color: var(--text); font-weight: 500; }
  .pages a::before { content: none; }
  .pages a:focus-visible, .pages button:focus-visible { outline: 2px solid var(--focus); outline-offset: -2px; }
  .pages .count, .pages :global(.count) { position: static; margin-left: auto; }
  a.member[aria-current="page"] { background: var(--selected); }
  .tree { flex: 1; min-height: 0; }
  .group { display: flex; justify-content: space-between; margin: 0; padding: 12px 16px 6px; color: var(--muted); font-size: 12.5px; font-weight: 600; }
  .group span { font-weight: 400; }
  .new-session { all: unset; box-sizing: border-box; display: flex; align-items: center; gap: 10px; width: 100%; height: 48px; padding: 0 16px 0 34px;
    color: var(--muted); font-size: 13px; cursor: pointer; }
  @media (hover: hover) { .new-session:hover { background: var(--hover); color: var(--text); } }
  .new-session:focus-visible { outline: 2px solid var(--focus); outline-offset: -2px; }
  .row { position: relative; display: flex; align-items: center; }
  /* Each level indents 24 px. A line leaves the parent's avatar at its center (48 px plus 24 per level) and turns into each
     child's avatar, and goes on while more children follow. It draws over hover and selection. */
  .guide { position: absolute; z-index: 1; top: 0; bottom: 0; width: 9px; pointer-events: none; }
  .guide.on::before, .guide.turn::after, .guide.stem { border-left: 1px solid var(--muted); opacity: 0.55; }
  .guide.on::before { content: ""; position: absolute; inset: 0 auto 0 0; }
  .guide.turn::after { content: ""; position: absolute; box-sizing: border-box; inset: 0 0 50% 0; border-bottom: 1px solid var(--muted); border-bottom-left-radius: 6px; }
  .guide.stem { top: calc(50% + 15px); }
  /* The chevron sits in the gutter left of the avatar. As in v1, a folded row's hidden count is part of the same
     button, but it sits on the row line beside the chevron. */
  .fold { all: unset; position: absolute; z-index: 1; top: 50%; transform: translateY(-50%); min-width: 16px; min-height: 24px; display: flex; align-items: center; justify-content: center;
    padding: 0 1px; border-radius: 4px; color: var(--muted); font-size: 11px; line-height: 1.1; font-variant-numeric: tabular-nums; cursor: pointer; }
  @media (hover: hover) { .fold:hover { color: var(--text); } }
  .fold:focus-visible { outline: 2px solid var(--focus); outline-offset: 0; }
  .fold[aria-expanded="false"] :global(svg) { transform: rotate(-90deg); }
  .row a.member { flex: 1; min-width: 0; }
  .renaming { flex: 1; min-width: 0; display: flex; }
  /* "N idle sessions" stands for idle siblings until opened. Its chevron sits in the fold gutter and its words line
     up with the names. */
  .idle { all: unset; position: relative; box-sizing: border-box; display: flex; align-items: center; gap: 12px; width: 100%; height: 32px; color: var(--muted);
    font-size: 12.5px; cursor: pointer; }
  .idle :global(svg) { flex: none; width: 16px; }
  .idle[aria-expanded="false"] :global(svg) { transform: rotate(-90deg); }
  @media (hover: hover) { .idle:hover { background: var(--hover); color: var(--text); } }
  .idle:focus-visible { outline: 2px solid var(--focus); outline-offset: -2px; }
  .watch { all: unset; display: grid; place-items: center; width: 24px; height: 24px; margin-right: 8px; border-radius: 6px; color: var(--muted); cursor: pointer; }
  @media (hover: hover) { .watch:hover { background: var(--hover); color: var(--text); } }
  .watch:focus-visible { outline: 2px solid var(--focus); outline-offset: 0; }
  /* A thumb gets v1's taller target, so a near miss does not open the DM. This follows the base rules it overrides. */
  @media (hover: none) { .fold { width: 24px; min-height: 44px; } .idle { height: 44px; } .watch { width: 40px; height: 40px; margin-right: 0; } }
  /* The name wins: a pointer shows a row's icons on hover, and the keyboard on focus; an open view keeps its icon. */
  @media (hover: hover) { .row:not(:hover, :focus-within) .watch:not(.open) { display: none; } }
</style>

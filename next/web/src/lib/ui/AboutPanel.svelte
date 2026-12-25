<script lang="ts">
  import AccountMenu from "./AccountMenu.svelte";
  import BoxFacts from "./BoxFacts.svelte";
  import FoldRow from "./FoldRow.svelte";
  import Icon, { type IconName } from "./Icon.svelte";
  import Modal from "./Modal.svelte";
  import ProfileMenu from "./ProfileMenu.svelte";
  import ServicesList from "./ServicesList.svelte";
  import SoulEditor from "./SoulEditor.svelte";
  import StatusPill from "./StatusPill.svelte";
  import SubscriptionsList from "./SubscriptionsList.svelte";
  import WrapText from "./WrapText.svelte";
  import { fromNow, fullTime } from "../feed.ts";
  import { forUser, waitingFor } from "../todos.ts";
  import { call } from "../client.ts";
  import { confirmClear, confirmClose } from "../session-confirms.ts";
  import { serviceSummary } from "../services.ts";
  import { descendants, holdRows } from "../session-tree.ts";
  import { sessionSubscriptions, subscriptionSummary } from "../subscriptions.ts";
  import type { RoomStore } from "../room.svelte.ts";
  import type { DiscordRoute, Responsibility, ResponsibilityKind, Service, SessionAccountResponse, SubscriptionInfo } from "../contract.gen.ts";
  // What a DM's session is, in the order the owner asks: who it is, the box it runs in, then what it holds. Its list of steps is short enough to
  // show whole, and each kind of hold is one line that opens its whole list in a modal, so the first two never leave
  // the screen and nothing pushes the panel sideways. A row without a value does not show, and a session holding nothing
  // simply ends after the box. The header and the composer already show the turn, its stop and the jobs.
  // `shown` is false while the panel is closed, and stops the box's figures.
  let { store, room, session, switchable, shown, navigate, onclosed }: {
    store: RoomStore; room: string; session: string; switchable: boolean; shown: boolean; navigate: (event: MouseEvent & { currentTarget: HTMLAnchorElement }) => void; onclosed: () => void;
  } = $props();
  let open = $derived(store.sessions.get(session));
  const marks = { open: "Open", doing: "In progress", done: "Done", waiting: "Waiting" };
  let steps = $derived(store.todos.get(session) ?? []);
  let parent = $derived(open?.parent && store.names.get(open.parent));
  // The relative time stays roughly true while the panel stays open.
  let now = $state(Date.now());
  $effect(() => { const timer = setInterval(() => { now = Date.now(); }, 30_000); return () => clearInterval(timer); });
  const ago = (at: string) => fromNow(at, Math.max(now, Date.parse(at)));
  // Only the owner gets an answer, so anyone else sees no Account row. A profile change can drop the choice.
  let account: SessionAccountResponse | undefined = $state();
  function loadAccount(): void {
    const asked = session;
    void call("session.account", { session: asked }).then(answer => { if (asked === session) account = answer; }, () => { if (asked === session) account = undefined; });
  }
  $effect(() => { void open?.profile; loadAccount(); });
  // Root's panel is the room's, so it shows all room subscriptions; a non-root session shows those scoped to or waking it.
  // A list that cannot load shows nothing.
  let isRoot = $derived(open !== undefined && !open.parent);
  let subscriptions: SubscriptionInfo[] = $state([]);
  let subscriptionsRoom = "";
  $effect(() => {
    if (!open) { subscriptions = []; subscriptionsRoom = ""; return; }
    if (!shown) return;
    const askedRoom = room, askedSession = session;
    void open.lastTurnAt;
    if (subscriptionsRoom !== askedRoom) { subscriptions = []; subscriptionsRoom = ""; }
    let active = true;
    void call("subscription.list", { room: askedRoom }).then(
      answer => { if (active && askedRoom === room && askedSession === session) { subscriptions = answer.subscriptions ?? []; subscriptionsRoom = askedRoom; } },
      () => { if (active && askedRoom === room && askedSession === session) { subscriptions = []; subscriptionsRoom = ""; } },
    );
    return () => { active = false; };
  });
  let services: Service[] = $state([]);
  let discord: DiscordRoute[] = $state([]);
  function loadServices(): void {
    const asked = room;
    void call("service.list", { room: asked }).then(answer => {
      if (asked === room) {
        services = answer.services ?? [];
        discord = answer.discord ?? [];
      }
    }, () => {
      if (asked === room) {
        services = [];
        discord = [];
      }
    });
  }
  $effect(() => {
    if (!isRoot) { services = []; discord = []; return; }
    if (!shown) return;
    void store.servicesVersion;
    loadServices();
  });
  // The engine's list of what this session still holds. Anything that can change it reads it again; one that cannot load shows nothing.
  let holds: Responsibility[] = $state([]);
  function loadHolds(): void {
    const asked = session;
    void call("session.responsibilities", { session: asked }).then(answer => { if (asked === session) holds = answer.items ?? []; }, () => { if (asked === session) holds = []; });
  }
  $effect(() => { void store.boxes.get(session); void open?.lastTurnAt; void steps.length; void store.running(session); loadHolds(); });
  const childOf = (name: string) => [...store.sessions.values()].find(item => item.name === name && item.parent === session);
  let held = $derived(holdRows(holds, name => {
    const child = childOf(name);
    return child && `/r/${encodeURIComponent(room)}/s/${encodeURIComponent(child.session)}`;
  }));
  let visibleSubscriptions = $derived(sessionSubscriptions(subscriptions, session, isRoot));
  let subs = $derived(subscriptionSummary(visibleSubscriptions));
  let svcs = $derived(serviceSummary(services, discord));
  const holdIcons: Partial<Record<ResponsibilityKind, IconName>> = { pr: "pr", issue: "issue", child: "people", terminal: "terminal", workflow: "list", question: "chat" };
  // Each hold, and the session's subscriptions and room's services, is one line here; the full list opens in a modal.
  let showing: ResponsibilityKind | "subscriptions" | "services" | "todo" | undefined = $state();
  $effect(() => { void session; showing = undefined; });
  let shownHold = $derived(held.find(row => row.kind === showing && row.opens));
  // A link in a modal goes where it says and takes the modal away with it.
  const follow = (event: MouseEvent & { currentTarget: HTMLAnchorElement }) => { showing = undefined; navigate(event); };
  // Closing ends this session and every session under it; the confirm says so, and what it hands over.
  async function askClose(event: MouseEvent & { currentTarget: HTMLButtonElement }): Promise<void> {
    const closing = session, done = onclosed;
    const under = descendants([...store.sessions.values()], closing);
    if (await confirmClose(closing, open?.name ?? "this session", under, id => store.names.get(id), event.currentTarget)) done();
  }
  async function askClear(event: MouseEvent & { currentTarget: HTMLButtonElement }): Promise<void> {
    await confirmClear(session, open?.name ?? "this session", event.currentTarget);
  }
  // An agent without a SOUL.md of its own has the default, which takes one quiet row.
  let editingSoul = $state(false);
  $effect(() => { void session; editingSoul = false; });
  let canClear = $derived(switchable && open !== undefined && !store.running(session) && !store.starting(session));
</script>

<div class="about">
  <div class="facts-scroll">
  <dl class="facts">
    {#if parent && open?.parent}<dt>Parent</dt><dd><a href={`/r/${encodeURIComponent(room)}/s/${encodeURIComponent(open.parent)}`} onclick={navigate}>{parent}</a></dd>{/if}
    {#if open?.profile}<dt>Profile</dt><dd>{#key session}<ProfileMenu {session} profile={open.profile} box={store.boxes.get(session)} {switchable} />{/key}</dd>{/if}
    {#if account}<dt>Account</dt><dd><AccountMenu {session} {account} {switchable} onchanged={loadAccount} /></dd>{/if}
  </dl>
  {#key session}<BoxFacts {store} {session} {shown} />{/key}
  {#snippet editSoul()}{#if switchable}<button type="button" class="action-link edit" aria-haspopup="dialog" aria-label="Edit SOUL.md" onclick={() => { editingSoul = true; }}>Edit</button>{/if}{/snippet}
  {#if open?.soul}
    <section>
      <h3>SOUL.md{@render editSoul()}</h3>
      {#key session}<FoldRow>{#snippet head()}<WrapText text={open?.soul ?? ""} />{/snippet}</FoldRow>{/key}
    </section>
  {:else if open}
    <dl class="facts"><dt>SOUL.md</dt><dd class="soul">Default{@render editSoul()}</dd></dl>
  {/if}
  {#if steps.length}
    <section>
      <h3>Todos<span class="hold-count">{steps.filter(step => step.state === "done").length}/{steps.length}</span></h3>
      <ul class="todo">{#each steps as step, index (index)}<li class:quiet={step.state === "done"} class:asks={forUser(step)}><span class="mark {step.state}" role="img" aria-label={marks[step.state]}>{#if step.state === "done"}<Icon name="check" size={14} />{/if}</span><div><WrapText text={step.text} />{#if step.state === "waiting"}<p class="when"><WrapText text={waitingFor(step)} /></p>{/if}</div></li>{/each}</ul>
    </section>
  {/if}
  {#if held.length || subs.count || svcs.count}
    <section>
      <h3>Holds</h3>
      {#snippet line(icon: IconName, label: string, count: number, blocked: boolean, health = "", failing = false)}
        <Icon name={icon} size={14} /><span class="hold-label">{label}<span class="hold-count">{count}</span></span>
        {#if blocked}<StatusPill tone="blocked" word label="Blocked" />{:else if failing}<StatusPill tone="failed" word label={health} />{:else if health}<span class="hold-health">{health}</span>{/if}
      {/snippet}
      <div class="holds">
        {#each held as row (row.kind)}
          {#if row.opens}<button type="button" class="hold" aria-haspopup="dialog" onclick={() => { showing = row.kind; }}>{@render line(holdIcons[row.kind] ?? "list", row.label, row.count, row.blocked)}<span class="go"><Icon name="forwardChevron" size={12} /></span></button>
          {:else}<div class="hold">{@render line(holdIcons[row.kind] ?? "list", row.label, row.count, row.blocked)}</div>{/if}
        {/each}
        {#if svcs.count}<button type="button" class="hold" aria-haspopup="dialog" onclick={() => { showing = "services"; loadServices(); }}>{@render line("stack", "Services", svcs.count, false, svcs.health, svcs.failing)}<span class="go"><Icon name="forwardChevron" size={12} /></span></button>{/if}
        {#if subs.count}<button type="button" class="hold" aria-haspopup="dialog" onclick={() => { showing = "subscriptions"; }}>{@render line("plug", "Subscriptions", subs.count, false, subs.health, subs.failing)}<span class="go"><Icon name="forwardChevron" size={12} /></span></button>{/if}
      </div>
    </section>
  {/if}
  </div>
  <div class="end">
  {#if open?.startedAt || open?.parent || canClear}
    <div class="endnote">
      {#if open?.startedAt}<p class="times"><time datetime={open.startedAt} title={fullTime(open.startedAt)}>Started {ago(open.startedAt)}</time>{#if open.lastTurnAt}<time datetime={open.lastTurnAt} title={fullTime(open.lastTurnAt)}>Last turn {ago(open.lastTurnAt)}</time>{/if}</p>{/if}
      {#if canClear || open?.parent}<span class="end-actions">{#if canClear}<button type="button" class="action-link" aria-haspopup="dialog" onclick={event => void askClear(event)}>Clear conversation…</button>{/if}{#if open?.parent}<button type="button" class="close-link" aria-haspopup="dialog" onclick={event => void askClose(event)}>Close session</button>{/if}</span>{/if}
    </div>
  {/if}
  </div>
</div>

{#if editingSoul && open}<SoulEditor {session} name={open.name} soul={open.soul ?? ""} onclose={() => { editingSoul = false; }} />{/if}
{#if shownHold}
  <Modal title={shownHold.label} count={shownHold.count} onclose={() => { showing = undefined; }}>
    <ul class="hold-items">
      {#each shownHold.items as item, index (index)}
        {@const child = shownHold.kind === "child" ? childOf(item.label) : undefined}
        <li>
          <p class="item-head"><Icon name={holdIcons[shownHold.kind] ?? "list"} size={14} />
            {#if item.href && item.internal}<a href={item.href} onclick={follow}>{item.label}</a>
            {:else if item.href}<a href={item.href} target="_blank" rel="noreferrer">{item.label}</a>
            {:else}<span>{item.label}</span>{/if}
            {#if child?.profile}<span class="item-meta">{child.profile}</span>{/if}
            {#if item.blocked}<StatusPill tone="blocked" word label="Blocked" />{/if}</p>
          {#if child?.goal}<p class="item-text"><WrapText text={child.goal} /></p>{/if}
        </li>
      {/each}
    </ul>
  </Modal>
{:else if showing === "subscriptions" && subs.count}
  <Modal title="Subscriptions" count={subs.count} onclose={() => { showing = undefined; }}>
    <SubscriptionsList subscriptions={visibleSubscriptions} name={id => store.names.get(id) ?? id} />
  </Modal>
{:else if showing === "services" && svcs.count}
  <Modal title="Services" count={svcs.count} onclose={() => { showing = undefined; }}>
    <ServicesList {services} {discord} {subscriptions} name={id => store.names.get(id) ?? id} {now} />
  </Modal>
{/if}

<style>
  .about { display: flex; flex-direction: column; flex: 1; min-width: 0; min-height: 0; font-size: 14px; }
  /* Never sideways: every row below wraps or clips its own text, and this keeps a stray long word from scrolling the panel. */
  .facts-scroll { display: flex; flex-direction: column; gap: 16px; flex: 1; min-height: 0; overflow-x: hidden; overflow-y: auto; padding: 16px; }
  /* The times and the close stay in one place above the machines, however much the session holds. */
  .end { display: grid; gap: 8px; padding: 8px 16px 12px; }
  /* An empty list of facts, as for a session still loading, takes no gap. */
  .about :global(.facts:empty) { display: none; }
  h3 { display: flex; align-items: baseline; gap: 6px; margin: 0 0 4px; font-size: 13px; font-weight: 600; line-height: 20px; }
  section { min-width: 0; }
  p { margin: 0; }
  .when, .times { color: var(--muted); font-size: 12.5px; line-height: 1.45; }
  .when { overflow-wrap: break-word; }
  /* Each time stays whole, so a narrow panel stacks them instead of leaving "ago" alone on a line. */
  .times { display: flex; flex-wrap: wrap; gap: 0 12px; }
  ul { display: grid; gap: 4px; margin: 0; padding: 0 0 0 16px; line-height: 1.45; overflow-wrap: break-word; }
  .quiet { color: var(--muted); }
  .todo { gap: 6px; padding: 0; list-style: none; }
  .todo li { display: grid; grid-template-columns: 14px minmax(0, 1fr); column-gap: 8px; line-height: 20px; }
  .mark { display: grid; place-items: center; height: 20px; color: var(--muted); }
  .mark:not(.done)::before { content: ""; box-sizing: border-box; width: 11px; height: 11px; border: 1.5px solid currentColor; border-radius: 50%; }
  .mark.doing { color: var(--focus); }
  .mark.doing::before { background: linear-gradient(90deg, currentColor 50%, transparent 50%); }
  .mark.waiting::before { border-style: dashed; }
  /* A step that waits for the user is the one thing here they have to do. */
  .asks .mark, .asks .when { color: var(--attention); }
  a, button { padding: 0; border: 0; border-radius: 4px; background: none; color: var(--focus); font: inherit; text-decoration: none; cursor: pointer; }
  .endnote { display: flex; flex-wrap: wrap; align-items: flex-end; justify-content: space-between; gap: 6px 12px; }
  .end-actions { display: flex; flex-wrap: wrap; gap: 4px 12px; }
  .action-link, .close-link { flex: none; color: var(--muted); font-size: 12.5px; line-height: 1.45; }
  .soul { display: flex; align-items: baseline; gap: 6px; }
  .edit { margin-left: auto; font-weight: 400; }
  .action-link:hover { color: var(--text); text-decoration: underline; }
  .close-link:hover { color: var(--danger); text-decoration: none; }
  a:hover, .close-link:hover { text-decoration: underline; }
  a:focus-visible, button:focus-visible { outline: 2px solid var(--focus); outline-offset: 2px; }
  /* A hold is one line: its icon, its label with the count beside it, and a state only when it needs the owner. The wash
     reaches past the text, and the margin takes it back, so the label lines up with the panel's text, as FoldRow's does. */
  .holds { display: grid; }
  .hold { display: grid; grid-template-columns: 14px minmax(0, 1fr) auto 12px; align-items: center; column-gap: 8px; box-sizing: border-box; width: calc(100% + 16px); min-height: 28px;
    margin: 0 -8px; padding: 4px 8px; border-radius: 6px; color: var(--text); line-height: 20px; text-align: left; }
  div.hold { grid-template-columns: 14px minmax(0, 1fr) auto; }
  .hold :global(svg) { color: var(--muted); }
  .hold-label { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .hold-count, .hold-health { color: var(--muted); font-size: 12.5px; font-variant-numeric: tabular-nums; }
  .hold-count { margin-left: 6px; }
  .hold-health { white-space: nowrap; }
  .go { grid-column: 4; display: grid; }
  button.hold:focus-visible { outline-offset: -2px; }
  @media (hover: hover) { button.hold:hover { background: var(--hover); } }
  @media (hover: none) { .hold { min-height: 40px; } }
  /* The modal's list: one item to a row, its whole name wrapped, its link, and its session's goal under a child. */
  .hold-items { display: grid; gap: 0; padding: 0; list-style: none; }
  .hold-items li { display: grid; gap: 2px; min-width: 0; padding: 8px 0; border-top: 1px solid var(--line); }
  .hold-items li:first-child { padding-top: 0; border-top: 0; }
  .hold-items li:last-child { padding-bottom: 0; }
  .item-head { display: flex; flex-wrap: wrap; align-items: center; gap: 2px 8px; min-width: 0; line-height: 20px; overflow-wrap: anywhere; }
  .item-head :global(svg) { flex: none; color: var(--muted); }
  .item-head a:hover { text-decoration: underline; }
  .item-meta { color: var(--muted); font-size: 12.5px; }
  .item-text { padding-left: 22px; color: var(--muted); font-size: 12.5px; overflow-wrap: anywhere; }
  @media (hover: none) { .hold-items li { padding: 12px 0; } }
</style>

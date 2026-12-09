<script lang="ts">
  import { untrack } from "svelte";
  import Icon from "./Icon.svelte";
  import StatusPill from "./StatusPill.svelte";
  import PromptUpdate from "./PromptUpdate.svelte";
  import StepList from "./StepList.svelte";
  import { clock, commandLine, eventGroups, formatTime, laneParts, ownWords, prKey, prWords, timeSpan, workIsBare, workParts, type Row, type SummaryPart } from "../feed.ts";
  import { changeLine, laneKinds, notice, wakingChanges, type NoticeKind } from "../notices.ts";
  import type { IconName } from "./Icon.svelte";
  import type { Event, PrSummary } from "../contract.gen.ts";
  import type { MediaRow } from "../media.ts";
  import type { TurnTranscripts } from "../transcripts.svelte.ts";

  let { row, name, opened, ontoggle, transcripts, transcriptOf, onjobs, prs, onmedia }: {
    row: Extract<Row, { kind: "work" }>; name: (session: string) => string; opened: ReadonlySet<string>; ontoggle: (key: string) => void;
    transcripts: ReadonlyMap<string, TurnTranscripts>; transcriptOf: (session: string) => TurnTranscripts; onjobs: (session: string) => void; prs: ReadonlyMap<string, PrSummary>; onmedia: (row: MediaRow) => void;
  } = $props();
  let open = $derived(opened.has(row.key));
  let bare = $derived(workIsBare(row.events, name, row.until));
  let events = $derived(row.events);
  let said = $derived(new Map(events.map(event => [event, notice(event, { name })])));
  // One lane per session that worked, failed sessions first. A lane holds the session's own notices; the rest of the
  // row's notices follow the lanes.
  // A prompt update that reached two or more sessions is said once for the row, with the sessions it reached, not in each lane.
  let folds = $derived([...events.reduce((folds, event) => {
    const one = said.get(event);
    if (event.type === "session.prompt_updated" && one?.foldKey) folds.set(one.foldKey, [...folds.get(one.foldKey) ?? [], event]);
    return folds;
  }, new Map<string, Extract<Event, { type: "session.prompt_updated" }>[]>())].flatMap(([key, updates]) => {
    const sessions = [...new Set(updates.map(update => update.body.session))];
    return sessions.length > 1 ? [{ key, updates, sessions }] : [];
  }));
  let folded = $derived(new Set<Event>(folds.flatMap(fold => fold.updates)));
  // A session gets a lane for its turns and for any notice about what it went through, such as a compaction that came
  // after its turn ended.
  let workers = $derived([...new Set(events.flatMap(event => { const one = said.get(event); return one?.session && laneKinds.has(one.kind) ? [one.session] : []; }))].sort((a, b) => Number(row.failedSessions.includes(b)) - Number(row.failedSessions.includes(a))));
  let lanes = $derived(workers.map(session => {
    const turns = events.some(event => (event.type === "turn.started" || event.type === "turn.ended") && event.body.session === session);
    return {
      session, turns,
      own: events.filter(event => said.get(event)?.session === session && !folded.has(event)),
      // Turns and computer use are the lane itself; a tool error is the failed step it names, when the lane has steps.
      marks: events.filter(event => { const one = said.get(event); return one?.session === session && one.kind !== "turn" && one.kind !== "computer" && (one.kind !== "tool" || !turns) && !folded.has(event); }),
    };
  }));
  let other = $derived(events.filter(event => { const one = said.get(event); return !(one?.session && workers.includes(one.session)) && event.type !== "turn.activity" && event.type !== "computer.changed" && !folded.has(event); }));
  let groups = $derived([...other.reduce((groups, event) => groups.set(event.type, [...groups.get(event.type) ?? [], event]), new Map<Event["type"], Event[]>()).values()]);
  let computerSessions = $derived([...new Set(events.flatMap(event => event.type === "computer.changed" ? [event.body.session] : []))]);
  // A lone lane opens with its row; with several, each opens on its own.
  const laneOpen = (session: string) => opened.has(`${row.key}-${session}`) !== (workers.length === 1);
  $effect(() => {
    if (!open) return;
    for (const lane of lanes) if (lane.turns && laneOpen(lane.session)) untrack(() => transcriptOf(lane.session).read(lane.own));
  });
  function computerUsage(session: string): string {
    let start: number | undefined, total = 0, uses = 0;
    for (const event of events) {
      if (event.type !== "computer.changed" || event.body.session !== session) continue;
      if (event.body.to === "running") { start = Date.parse(event.at); uses++; }
      else if (start !== undefined) { total += Math.max(0, Date.parse(event.at) - start); start = undefined; }
    }
    const minutes = Math.round(total / 60_000);
    return `${name(session)} used its computer${uses ? ` ${uses} ${uses === 1 ? "time" : "times"}` : ""}${minutes ? `, ${minutes} min in all` : ""}`;
  }
  let allWorkers = $derived(opened.has(`${row.key}-all`));
  const line = (event: Event) => said.get(event)?.line ?? "";
  // An opened row's icon for each kind of notice; the rest are list items, and trouble shows a warning sign.
  const icons: Partial<Record<NoticeKind, IconName>> = { closed: "close", started: "person", decision: "check", request: "shield", feed: "inbox", sent: "send", job: "terminal", background: "terminal", compaction: "stack", prompt: "edit", profile: "gear", restart: "restore", pr: "pr", "pr-update": "pr" };
</script>

{#snippet requestDetails(event: Extract<Event, { type: "op.requested" }>)}<details><summary>Request details <span class="details-chevron"><Icon name="chevron" size={14} /></span></summary>
  <p>Target: {event.body.card.target.kind}{#if event.body.card.target.name}{" · "}{event.body.card.target.name}{/if}</p>
  {#if event.body.card.body}<p>{event.body.card.body}</p>{/if}
  {#if event.body.card.command?.length}<pre>{commandLine(event.body.card.command)}</pre>{/if}
  {#each event.body.card.changes ?? [] as change (change.field)}<p>{change.field}: {change.old || "none"} → {change.new || "none"}</p>{/each}
</details>{/snippet}

{#snippet feedLine(event: Extract<Event, { type: "service.message" }>)}
  {@const service = event.body.service || "feed"}
  {@const rest = line(event).slice(event.body.service.length)}
  {service} <span class="feed-tag">feed</span>{#if rest && !rest.startsWith(" · ") && !rest.startsWith(": ")}{" · "}{/if}{rest}
{/snippet}

<!-- A collapsed line's parts after the same dot; trouble shows in warning tone with its sign. -->
{#snippet parts(list: SummaryPart[])}{#each list as part, index (part.text)}{#if index}{" · "}{/if}{#if part.tone}<span class="warn"><Icon name="warning" size={13} />{part.text}</span>{:else}{part.text}{/if}{/each}{/snippet}

<!-- One notice's words: a pull request links to it, a feed message names its feed, and a job offers the jobs list. In
  its session's own lane (own), a line drops the session's name. -->
{#snippet words(event: Event, own = false)}{@const one = said.get(event)}{@const text = own && one?.session ? ownWords(one.line, name(one.session)) : one?.line}{#if event.type === "github.pr.opened"}{@const pr = prs.get(prKey(event.body.repo, event.body.number))}<a href={event.body.url} target="_blank" rel="noopener noreferrer">{text}</a>{#if pr}{#each prWords(pr) as word (word.label)}{" · "}{#if word.tone}<StatusPill tone={word.tone} label={word.label} word />{:else}{word.label}{/if}{/each}{/if}{:else if event.type === "github.pr.changed"}{#each wakingChanges(event.body) as change, index (change.pr.url)}{#if index}{" · "}{/if}<a href={change.pr.url} target="_blank" rel="noopener noreferrer">{changeLine(change)}</a>{/each}{:else if event.type === "service.message"}{@render feedLine(event)}{:else if event.type === "session.prompt_updated"}<PromptUpdate sections={event.body.sections ?? []} lead={own ? "Prompt update" : `${name(event.body.session)}'s prompt update`} open={opened.has(`${row.key}-p${event.seq}`)} ontoggle={() => ontoggle(`${row.key}-p${event.seq}`)} />{:else}{text}{/if}{#if event.type === "shell.job.ended" || one?.kind === "background"}{@const session = one?.session ?? ""}{" "}<button type="button" class="retry" onclick={() => onjobs(session)}>View jobs</button>{/if}{/snippet}

<!-- A notice in a session's lane, between the steps it came between. -->
{#snippet mark(key: string)}{@const event = events.find(event => String(event.seq) === key)}{#if event}{@const one = said.get(event)}
  <div class="mark" class:prompt={event.type === "session.prompt_updated"} class:warning={one?.tone === "warning"} class:failed={one?.tone === "failed"} title={one?.detail}>
    <Icon name={one?.tone ? "warning" : icons[one?.kind ?? "notice"] ?? "list"} size={14} />
    <span>{@render words(event, true)}{#if event.type === "op.requested"}{@render requestDetails(event)}{/if}</span>
    <time datetime={event.at}>{clock(event.at)}</time>
  </div>{/if}{/snippet}

{#snippet summary()}<span class="summary">{@render parts(workParts(row.events, name, row.until))} <time datetime={row.events[0].at}>{row.events.length > 1 || row.until ? timeSpan(row.events[0].at, row.until ?? row.events.at(-1)?.at ?? row.events[0].at) : clock(row.events[0].at)}</time></span>{/snippet}

<div class="work">
  <span class="glyph" aria-hidden="true"><svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M12 3 3 8l9 5 9-5zM3 13l9 5 9-5" /></svg></span>
  <div class="body">
    {#if bare}<div class="bare">{@render summary()}</div>{:else}<button type="button" class="fold" aria-expanded={open} onclick={() => ontoggle(row.key)}>
      {@render summary()}
      <span class="chevron" class:open><Icon name="chevron" size={14} /></span>
    </button>{/if}
    {#if open}<div class="opened">
      {#if lanes.length}<ul class="lanes">{#each lanes.slice(0, allWorkers ? undefined : 6) as lane (lane.session)}
        {@const key = `${row.key}-${lane.session}`}
        {@const shown = laneOpen(lane.session)}
        {@const transcript = transcripts.get(lane.session)?.of(lane.own)}
        {@const marks = lane.marks.map(event => ({ at: event.at, key: String(event.seq) }))}
        <li class="lane">
          <button class="detail lane-head" type="button" aria-expanded={shown} onclick={() => ontoggle(key)}><span>{@render parts(laneParts(lane.session, lane.own, row.inputs, name))}</span><span class="chevron" class:open={shown}><Icon name="chevron" size={14} /></span></button>
          {#if shown}<div class="lane-body">
            {#if !lane.turns}<StepList steps={[]} truncated={false} id={key} {opened} {ontoggle} session={lane.session} {onmedia} {marks} {mark} />
            {:else if transcript === "loading" || !transcript}<p>Loading steps…</p>
            {:else if transcript === "failed"}<p>The steps did not load. <button type="button" class="retry" onclick={() => transcriptOf(lane.session).read(lane.own, true)}>Retry</button></p>{#if marks.length}<StepList steps={[]} truncated={false} id={key} {opened} {ontoggle} session={lane.session} {onmedia} {marks} {mark} />{/if}
            {:else if transcript.steps.length || transcript.truncated || marks.length}<StepList steps={transcript.steps} truncated={transcript.truncated} id={key} {opened} {ontoggle} session={lane.session} {onmedia} {marks} {mark} />
            {:else}<p>No steps were recorded.</p>{/if}
          </div>{/if}
        </li>
      {/each}{#if !allWorkers && lanes.length > 6}<li><button class="detail" type="button" onclick={() => ontoggle(`${row.key}-all`)}>Show {lanes.length - 6} more sessions</button></li>{/if}</ul>{/if}
      <ul>{#each folds as fold (fold.key)}{@const first = fold.updates[0]}<li class="prompt"><Icon name="edit" size={14} /><span><PromptUpdate sections={first.body.sections ?? []} lead={`Prompt update for ${fold.sessions.length} sessions`} open={opened.has(`${row.key}-f${fold.key}`)} ontoggle={() => ontoggle(`${row.key}-f${fold.key}`)}>
        <p>Reached {fold.sessions.map(name).join(", ")}</p>
      </PromptUpdate></span><time datetime={first.at}>{formatTime(first.at)}</time></li>{/each}{#each computerSessions as session (session)}<li><Icon name="monitor" size={14} /><span>{computerUsage(session)}</span></li>{/each}{#each groups as group (group[0].type)}{@const one = said.get(group[0])}{#if one?.line}<li class:warning={one.tone === "warning"} class:failed={one.tone === "failed"} title={one.detail}><Icon name={one.tone ? "warning" : icons[one.kind] ?? "list"} size={14} />{#if group.length === 1}<span>{@render words(group[0])}</span>{:else}<button class="detail" type="button" aria-expanded={opened.has(`${row.key}-${group[0].type}`)} onclick={() => ontoggle(`${row.key}-${group[0].type}`)}>{group.length} {eventGroups[group[0].type]} <Icon name="chevron" size={14} /></button>{/if}<time datetime={group[0].at}>{formatTime(group[0].at)}</time></li>{#if group.length === 1 && group[0].type === "op.requested"}<li class="step">{@render requestDetails(group[0])}</li>{/if}{#if group.length > 1 && opened.has(`${row.key}-${group[0].type}`)}{#each group as event (event.seq)}<li class="step"><span>{@render words(event)}</span><time datetime={event.at}>{formatTime(event.at)}</time></li>{#if event.type === "op.requested"}<li class="step">{@render requestDetails(event)}</li>{/if}{/each}{/if}{/if}{/each}</ul>
    </div>{/if}
  </div>
</div>

<style>
  /* A work row's text starts at the message text, and its glyph sits in the avatar column, so it reads as under the message. */
  .work { display: grid; grid-template-columns: 14px minmax(0, 1fr); gap: 10px; padding: 7px 16px 7px calc(var(--gutter) - 24px); color: var(--muted); font-size: 13px; font-variant-numeric: tabular-nums; }
  .glyph { display: flex; justify-content: center; padding-top: 5px; }
  .body { min-width: 0; }
  .fold { all: unset; display: flex; align-items: flex-start; gap: 8px; width: 100%; min-height: 24px; cursor: pointer; border-radius: 6px; }
  .bare { display: flex; min-height: 24px; }
  .fold:hover, .retry:hover { color: var(--text); }
  .fold:focus-visible, .retry:focus-visible { outline: 2px solid var(--focus); outline-offset: 2px; }
  /* The chevron follows the text, so it reads as this line's; the whole row is still the button. */
  .summary { min-width: 0; padding-top: 3px; overflow-wrap: anywhere; }
  /* On a phone most summaries wrap, so the chevrons keep one column at the row's end. */
  @media (max-width: 640px) { .summary { flex: 1; } }
  time { color: var(--muted); opacity: .8; white-space: nowrap; }
  /* The time is the line's last part, after the same dot as the others, so when it wraps it starts at the text's edge. */
  .summary time::before { content: "· "; }
  /* On a phone the time often wraps, and a line must not start with the dot. */
  @media (max-width: 640px) { .summary time::before { content: none; } }
  .chevron { display: inline-flex; flex: none; padding-top: 4px; transform: rotate(-90deg); }
  .chevron.open { transform: none; }
  .opened { margin: 4px 0 4px 10px; padding-left: 16px; border-left: 1px solid var(--line); }
  ul { margin: 0; padding: 0; list-style: none; }
  li { display: flex; gap: 12px; padding: 4px 0; }
  li span { flex: 1; min-width: 0; overflow-wrap: anywhere; }
  p { margin: 0; padding: 2px 0; }
  .retry, .detail { all: unset; cursor: pointer; color: var(--focus); }
  /* A touch target keeps 40 px without growing its line: the margins give back what the height adds. */
  @media (hover: none) { .retry { display: inline-flex; align-items: center; min-height: 40px; margin-block: -10px; vertical-align: middle; } }
  .detail { display: inline-flex; align-items: center; gap: 6px; color: inherit; overflow-wrap: anywhere; }
  li > .detail { flex: 1; min-width: 0; }
  .detail:focus-visible { outline: 2px solid var(--focus); }
  .opened > .detail { display: flex; width: 100%; }
  .opened > .detail time { margin-left: auto; }
  /* Each session that worked has a lane: its header says what woke it and how it went, and it opens to its steps with its
     notices between them. */
  .lanes { display: flex; flex-direction: column; }
  .lanes > li { display: block; padding: 0; }
  .lane-head { display: flex; align-items: flex-start; gap: 8px; width: 100%; min-height: 24px; padding: 2px 0; border-radius: 6px; }
  /* As on the row's line, the chevron follows the text, and on a phone the chevrons keep one column at the end. */
  .lane-head > span:first-child { flex: 0 1 auto; min-width: 0; padding-top: 2px; overflow-wrap: anywhere; }
  @media (max-width: 640px) { .lane-head > span:first-child { flex: 1; } }
  .lane-head:hover { color: var(--text); }
  .lane-body { margin: 2px 0 8px 6px; padding-left: 12px; border-left: 1px solid var(--line); }
  .mark { display: flex; align-items: center; gap: 8px; min-height: 28px; }
  .mark > span { flex: 1; min-width: 0; overflow-wrap: anywhere; }
  .mark time { font-size: 11px; }
  /* A prompt update opens to its diff below its line, so its icon and time stay with that line. */
  .mark.prompt { align-items: flex-start; padding: 4px 0; }
  .mark.prompt > :global(svg) { flex: none; margin-top: 3px; }
  .mark.prompt time { margin-top: 2px; }
  /* On a phone an open prompt update's sections take the line's whole width, under its icon and its time, and a lane
     indents less, so a diff has room to read. */
  @media (max-width: 700px) {
    .prompt { display: grid; grid-template-columns: auto minmax(0, 1fr) auto; column-gap: 8px; }
    .prompt > span { display: contents; }
    .prompt > span > :global(.sections) { grid-column: 1 / -1; grid-row: 2; }
    .prompt > time { grid-column: 3; grid-row: 1; }
    .lane-body { margin-left: 2px; padding-left: 8px; }
  }
  /* Trouble reads in the attention color, with its sign, wherever it shows. */
  .warn { color: var(--attention); white-space: nowrap; }
  .warn :global(svg) { margin-right: 4px; vertical-align: -2px; }
  .warning { color: var(--attention); }
  .failed { color: var(--danger); }
  .step { margin-left: 16px; }
  details { flex: 1; min-width: 0; overflow-wrap: anywhere; }
  summary { display: flex; align-items: center; gap: 8px; cursor: pointer; list-style: none; }
  summary::-webkit-details-marker { display: none; }
  .details-chevron { flex: none; margin-left: auto; display: inline-flex; transform: rotate(-90deg); }
  details[open] .details-chevron { transform: none; }
  .feed-tag { display: inline-block; margin: 0 2px; padding: 0 5px; border: 1px solid var(--line); border-radius: 999px; color: var(--muted); font-size: 11px; line-height: 16px; vertical-align: 1px; }
  pre { white-space: pre-wrap; overflow-wrap: anywhere; }
</style>

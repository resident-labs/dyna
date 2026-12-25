<script lang="ts">
  import type { Snippet } from "svelte";
  import { call, SignedOut } from "../client.ts";
  import type { RoomSummary } from "../contract.gen.ts";
  import { pauseProblem, roomChips, roomLine, roomPill, roomSummary, settingsRooms } from "../rooms.ts";
  import Avatar from "./Avatar.svelte";
  import RoomCouncil from "./RoomCouncil.svelte";
  import StatusPill from "./StatusPill.svelte";
  import ItemList from "./settings/ItemList.svelte";
  import ListDetail from "./settings/ListDetail.svelte";
  // Settings > Rooms: every room with its state, including paused rooms that left the left rail, and a Pause or Resume
  // button on each row. Rooms come live from Attention, so room.paused and room.resumed update the list at once.
  let { bar, rooms, operate, navigate, signedout, selected, onselect, onclose }: {
    bar: Snippet<[string, number | undefined, Snippet | undefined]>;
    rooms: readonly RoomSummary[] | undefined; operate: boolean;
    navigate: (event: MouseEvent & { currentTarget: HTMLAnchorElement }) => void;
    signedout: () => void; selected: string | undefined; onselect: (room: string, open: boolean) => void; onclose: () => void;
  } = $props();

  let items = $derived(rooms && settingsRooms(rooms));
  let item = $derived(items?.find(each => each.id === selected));
  let toggling: string | undefined = $state();
  let problem: { id: string; text: string } | undefined = $state();

  async function toggle(target: RoomSummary) {
    if (toggling) return;
    toggling = target.id; problem = undefined;
    await call("room.pause", { room: target.id, paused: !target.paused }).catch((reason: unknown) => {
      if (reason instanceof SignedOut) signedout();
      else problem = { id: target.id, text: pauseProblem(reason) };
    });
    toggling = undefined;
  }

  const plural = (n: number, one: string, many: string) => `${n.toLocaleString("en")} ${n === 1 ? one : many}`;
</script>

{#snippet row(each: RoomSummary)}{@const pill = roomPill(each)}
  <Avatar kind="room" name={each.name} size={24} />
  <span class="lines"><span class="title"><span class="name" title={each.name}>{each.name}</span>{#if pill}<StatusPill tone={pill.tone} label={pill.label} />{/if}</span>
    <span class="line">{roomLine(each)}</span></span>
  {#if operate}<button type="button" class="btn toggle" disabled={toggling === each.id} onclick={() => void toggle(each)}>{toggling === each.id ? (each.paused ? "Resuming…" : "Pausing…") : (each.paused ? "Resume" : "Pause")}</button>{/if}
{/snippet}

{#snippet tools()}
  {#if problem && problem.id !== selected}<p class="problem list-problem" role="alert">{items?.find(each => each.id === problem!.id)?.name}: {problem.text}</p>{/if}
{/snippet}

{#snippet list({ drill, select }: { drill: boolean; select: (key: string, open: boolean) => void })}
  <ItemList {items} key={each => each.id} text={each => `${each.name} ${each.paused ? "paused" : "active"}`} noun={["room", "rooms"]} label="Rooms"
    chips={roomChips} {row} {tools} {selected} {drill} onselect={select} />
{/snippet}

{#snippet detail()}
  {#if item}
    <div class="section"><strong class="head">State</strong>
      <p class="small muted">{item.paused ? "Paused. This room left the left rail and starts no new turns. It stays reachable here, by URL, and in the command palette." : "Active. This room shows in the left rail and starts turns as messages arrive."}</p>
      <div class="actions">
        {#if operate}<button type="button" class="btn" class:fill={item.paused} disabled={toggling === item.id} onclick={() => void toggle(item!)}>{toggling === item.id ? (item.paused ? "Resuming…" : "Pausing…") : (item.paused ? "Resume" : "Pause")}</button>{/if}
        <a class="btn link" href={`/r/${encodeURIComponent(item.id)}`} onclick={navigate}>Open room</a>
      </div></div>
    {#if problem?.id === item.id}<p class="problem" role="alert">{problem.text}</p>{/if}
    {#key item.id}<RoomCouncil room={item.id} {operate} />{/key}
  {:else}<p class="muted">That room is gone, or the link is wrong.</p>
  {/if}
{/snippet}

{#snippet summary()}
  {#if items}{@const sum = roomSummary(items)}
    <p class="muted"><span class="fact">{plural(sum.total, "room", "rooms")}</span>
      {#if sum.paused}<span class="fact">· <StatusPill tone="warning" label={`${sum.paused.toLocaleString("en")} paused`} /></span>{/if}</p>{/if}
{/snippet}

{#snippet header()}{@render bar("Rooms", items?.length, undefined)}{/snippet}

<ListDetail bar={header} empty={items?.length === 0} label="Rooms" title={item?.name ?? "Not found"} open={!!items && selected !== undefined} {onselect} {onclose} {list} {detail} {summary} />

<style>
  .toggle { flex: none; min-height: 28px; padding: 0 10px; font-size: 12.5px; white-space: nowrap; }
  .head { font-size: 14px; }
  .link { text-decoration: none; }
  .problem { margin: 0; color: var(--danger); font-size: 13px; font-weight: 500; overflow-wrap: anywhere; }
  .list-problem { flex-basis: 100%; }
</style>

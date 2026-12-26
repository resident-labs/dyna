<script lang="ts">
  import { call } from "../client.ts";
  import type { SessionSummary } from "../contract.gen.ts";
  import { confirm } from "../modal.ts";
  import { soulProblem } from "../soul.ts";
  import Avatar from "./Avatar.svelte";
  import FoldRow from "./FoldRow.svelte";
  import ProfileSelector from "./ProfileSelector.svelte";
  import SoulEditor from "./SoulEditor.svelte";
  import WrapText from "./WrapText.svelte";
  // The sessions that run a room, in its settings: who they are, each one's SOUL.md, and who joins or leaves.
  // A room with one member is run by root as ever, and a second member makes a council.
  let { room, operate }: { room: string; operate: boolean } = $props();

  let members: SessionSummary[] = $state([]);
  let editing: SessionSummary | undefined = $state(), adding = $state(false);
  let soul = $state(""), profile = $state("");
  let busy = $state(false), failure = $state("");
  let problem = $derived(soulProblem(soul));

  const load = () => call("session.list", { room }).then(list => { members = (list.sessions ?? []).filter(item => !item.parent); }, () => { failure = "The members did not load. Reload the page."; });
  $effect(() => { void load(); });

  function add() { adding = true; soul = ""; profile = members[0]?.profile ?? ""; failure = ""; }
  async function save() {
    if (busy || problem) return;
    busy = true; failure = "";
    await call("council.add", { room, soul, profile })
      .then(() => { adding = false; return load(); }, (reason: unknown) => { failure = reason instanceof Error ? reason.message : "That did not save. Try again."; });
    busy = false;
  }
  const remove = (member: SessionSummary) => confirm({ title: `Take ${member.name} off the council?`, message: "It joins the crew and keeps its conversation and files. Another member takes over its jobs.",
    action: "Remove", run: async () => { await call("council.remove", { session: member.id }); await load(); }, failed: "It is still a member. Try again." });
</script>

{#snippet form()}
  <form onsubmit={event => { event.preventDefault(); void save(); }}>
    <label>SOUL.md
      <textarea bind:value={soul} rows="4" placeholder="Who it is, how it acts and what its job is, such as: You look for what breaks."></textarea>
      {#if problem}<small class="problem">{problem}</small>{/if}
    </label>
    <ProfileSelector bind:value={profile} />
    <div class="actions"><button type="submit" class="btn fill" disabled={busy || !!problem || !profile}>{busy ? "Saving…" : "Add member"}</button>
      <button type="button" class="btn" disabled={busy} onclick={() => adding = false}>Cancel</button></div>
  </form>
{/snippet}

<div class="section"><strong class="head">{members.length > 1 ? "Council" : "Run by"}</strong>
  {#if members.length > 1}<p class="small muted">These members run the room as equals. @council reaches whichever one is free.</p>{/if}
  <ul>
    {#each members as member (member.id)}
      <li><Avatar kind="session" name={member.name} root size={24} />
        <span class="who"><span><strong>{member.name}</strong> <small>{member.profile}</small></span>
          {#if member.soul}<div class="muted"><FoldRow>{#snippet head()}<WrapText text={member.soul ?? ""} />{/snippet}</FoldRow></div>{/if}</span>
        {#if operate}<span class="buttons"><button type="button" class="btn" onclick={() => { editing = member; }}>Edit</button>
          {#if members.length > 1}<button type="button" class="btn" onclick={() => void remove(member)}>Remove</button>{/if}</span>{/if}</li>
    {/each}
  </ul>
  {#if adding}{@render form()}{:else if operate}<div class="actions"><button type="button" class="btn" onclick={add}>Add a member</button></div>{/if}
  {#if failure}<p class="problem" role="alert">{failure}</p>{/if}
</div>
{#if editing}<SoulEditor session={editing.id} name={editing.name} soul={editing.soul ?? ""} onclose={() => { editing = undefined; }} onsaved={() => void load()} />{/if}

<style>
  .head { font-size: 14px; }
  ul { display: grid; gap: 12px; margin: 0; padding: 0; list-style: none; }
  li { display: flex; align-items: flex-start; gap: 10px; font-size: 14px; }
  .who { flex: 1; min-width: 0; display: grid; gap: 2px; overflow-wrap: anywhere; }
  .who small { color: var(--muted); font-size: 12.5px; }
  .buttons { display: flex; gap: 6px; }
  .buttons .btn { min-height: 28px; padding: 0 10px; font-size: 12.5px; }
  form { display: grid; gap: 12px; padding-top: 4px; }
  label { display: grid; gap: 6px; font-size: 13px; font-weight: 600; }
  textarea { box-sizing: border-box; width: 100%; padding: 9px 10px; border: 1px solid var(--line); border-radius: 6px; background: transparent; color: var(--text); font: inherit; font-weight: 400; resize: vertical; }
  textarea:focus-visible { outline: 2px solid var(--focus); outline-offset: 2px; }
  .problem { margin: 0; color: var(--danger); font-size: 13px; font-weight: 500; overflow-wrap: anywhere; }
</style>

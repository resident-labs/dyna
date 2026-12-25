<script lang="ts">
  import { call } from "../client.ts";
  import type { SessionSummary } from "../contract.gen.ts";
  import { confirm } from "../modal.ts";
  import { perspectiveProblem } from "../perspective.ts";
  import Avatar from "./Avatar.svelte";
  import ProfileSelector from "./ProfileSelector.svelte";
  // The sessions that run a room, in its settings: who they are, where each one looks first, and who joins or leaves.
  // A room with one member is run by root as ever, and a second member makes a council.
  let { room, operate }: { room: string; operate: boolean } = $props();

  let members: SessionSummary[] = $state([]);
  let editing: string | undefined = $state(); // a member's ID, or "" for a new one
  let perspective = $state(""), profile = $state("");
  let busy = $state(false), failure = $state("");
  let problem = $derived(perspectiveProblem(perspective));

  const load = () => call("session.list", { room }).then(list => { members = (list.sessions ?? []).filter(item => !item.parent); }, () => { failure = "The members did not load. Reload the page."; });
  $effect(() => { void load(); });

  function edit(member?: SessionSummary) {
    editing = member?.id ?? ""; perspective = member?.perspective ?? ""; profile = members[0]?.profile ?? ""; failure = "";
  }
  async function save() {
    if (busy || problem) return;
    busy = true; failure = "";
    await (editing ? call("council.set", { session: editing, perspective }) : call("council.add", { room, perspective, profile }))
      .then(() => { editing = undefined; return load(); }, (reason: unknown) => { failure = reason instanceof Error ? reason.message : "That did not save. Try again."; });
    busy = false;
  }
  const remove = (member: SessionSummary) => confirm({ title: `Take ${member.name} off the council?`, message: "It joins the crew and keeps its conversation and files. Another member takes over its jobs.",
    action: "Remove", run: async () => { await call("council.remove", { session: member.id }); await load(); }, failed: "It is still a member. Try again." });
</script>

{#snippet form()}
  <form onsubmit={event => { event.preventDefault(); void save(); }}>
    <label>Perspective
      <textarea bind:value={perspective} rows="2" placeholder="Where it looks first, such as: Try to break it."></textarea>
      {#if problem && perspective}<small class="problem">{problem}</small>{/if}
    </label>
    {#if !editing}<ProfileSelector bind:value={profile} />{/if}
    <div class="actions"><button type="submit" class="btn fill" disabled={busy || !!problem || (!editing && !profile)}>{busy ? "Saving…" : editing ? "Save" : "Add member"}</button>
      <button type="button" class="btn" disabled={busy} onclick={() => editing = undefined}>Cancel</button></div>
  </form>
{/snippet}

<div class="section"><strong class="head">{members.length > 1 ? "Council" : "Run by"}</strong>
  {#if members.length > 1}<p class="small muted">These members run the room as equals. @council reaches whichever one is free.</p>{/if}
  <ul>
    {#each members as member (member.id)}
      <li><Avatar kind="session" name={member.name} root size={24} />
        <span class="who"><span><strong>{member.name}</strong> <small>{member.profile}</small></span>
          {#if editing === member.id}{@render form()}{:else if member.perspective}<span class="muted">{member.perspective}</span>{/if}</span>
        {#if operate && members.length > 1 && editing !== member.id}<span class="buttons"><button type="button" class="btn" onclick={() => edit(member)}>Edit</button>
          <button type="button" class="btn" onclick={() => void remove(member)}>Remove</button></span>{/if}</li>
    {/each}
  </ul>
  {#if editing === ""}{@render form()}{:else if operate}<div class="actions"><button type="button" class="btn" onclick={() => edit()}>Add a member</button></div>{/if}
  {#if failure}<p class="problem" role="alert">{failure}</p>{/if}
</div>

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

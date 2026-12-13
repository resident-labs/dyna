<script lang="ts">
  import { tick } from "svelte";
  import { call } from "../client.ts";
  import type { HostSummary } from "../contract.gen.ts";
  import { diskLow, hostLabel, machines } from "../hosts.ts";
  import type { TerminalTarget } from "../terminal.ts";
  import Icon from "./Icon.svelte";
  import StatusPill from "./StatusPill.svelte";

  type Session = { id: string; name: string; root: boolean };
  let { sessions, current, active, onshell, onnew, home = false }: {
    sessions: Session[]; current?: string; active?: boolean; onshell?: (item: Session) => void; home?: boolean;
    onnew: (target: TerminalTarget, label: string, root?: boolean) => void;
  } = $props();
  let direct = $derived(sessions.find(item => item.id === current));
  let root: HTMLElement;
  let button: HTMLButtonElement;
  let menu: HTMLElement | undefined = $state();
  let hosts = $state<Promise<HostSummary[]> | undefined>();
  const items = () => Array.from(menu?.querySelectorAll<HTMLButtonElement>("[role=menuitem]") ?? []);
  async function toggle() {
    if (hosts) { hosts = undefined; return; }
    // Ready boxes are available immediately. A late host list must never open a shell by itself.
    hosts = call("host.list", {}).then(list => machines(list.hosts ?? []));
    await tick();
    (items()[0] ?? menu)?.focus();
  }
  function walk(event: KeyboardEvent) {
    const rows = items(), at = rows.findIndex(item => item === document.activeElement);
    const to = { ArrowDown: at + 1, ArrowUp: at - 1, Home: 0, End: rows.length - 1 }[event.key];
    if (to !== undefined) { event.preventDefault(); rows[(to + rows.length) % rows.length]?.focus(); }
    if (event.key === "Escape" || event.key === "Tab") { event.stopPropagation(); hosts = undefined; button.focus(); }
  }
</script>

<svelte:window onpointerdown={event => { if (hosts && !event.composedPath().includes(root)) hosts = undefined; }} />
<span class="terminal" class:home bind:this={root}>
  {#if direct}{@const item = direct}
    <button type="button" class="work-action" class:live={active} aria-pressed={active} aria-label="Terminal"
      title={active ? `Show ${direct.name}’s terminal` : `Open a terminal in ${direct.name}’s box`}
      onclick={() => { hosts = undefined; onshell?.(item); }}><Icon name="terminal" /><span class="caption">Terminal</span></button>
  {/if}
  <button type="button" bind:this={button} class="work-action" class:split={direct} aria-haspopup="menu" aria-expanded={!!hosts}
    aria-label="New terminal" title="New terminal" onclick={toggle}>
    {#if !direct}<Icon name="terminal" /><span class="caption">Terminal</span>{/if}<Icon name="chevron" size={13} />
  </button>
  {#if hosts}
    <div class="list" role="menu" aria-label="New terminal" tabindex="-1" bind:this={menu} onkeydown={walk}>
      {#if sessions.length}<p class="label">Sessions</p>{/if}
      {#each sessions as item (item.id)}
        <button type="button" role="menuitem" tabindex="-1" onclick={() => { hosts = undefined; onnew({ box: item.id }, item.name, item.root); }}>{item.name}</button>
      {/each}
      {#await hosts}<p class="label" role="status">Loading hosts…</p>
      {:then machines}
        {#if machines.length}<p class="label">Hosts</p>{:else if !sessions.length}<p class="label">No terminals available</p>{/if}
        {#each machines as host (host.name)}
          <button type="button" role="menuitem" tabindex="-1" onclick={() => { hosts = undefined; onnew({ host: host.name }, hostLabel(host.name)); }}>{hostLabel(host.name)}{#if diskLow(host)}<StatusPill tone="warning" label="Disk low" />{/if}</button>
        {/each}
      {:catch}<p class="label" role="status">Couldn’t load hosts</p>{/await}
    </div>
  {/if}
</span>

<style>
  .terminal { flex: none; display: flex; position: relative; }
  .terminal .work-action.split { padding: 0; width: 24px; }
  .terminal .work-action:has(+ .split) { padding-right: 4px; }
  .home .work-action { width: auto; display: flex; gap: 6px; padding: 0 8px; font-size: 13px; font-weight: 500; }
  .list { position: absolute; z-index: 5; right: 0; bottom: calc(100% + 6px); width: min(256px, 90vw); max-height: min(480px, var(--app-height, 100dvh) - 72px); overflow-y: auto; padding: 4px;
    background: var(--raised); border: 1px solid var(--line); border-radius: 8px; box-shadow: 0 6px 20px var(--shadow-md); }
  .home .list { left: 0; right: auto; }
  :global(.floating) .home .list { top: calc(100% + 4px); bottom: auto; }
  .label { margin: 6px 8px 2px; }
  .list [role="menuitem"] { width: 100%; box-sizing: border-box; height: auto; display: flex; justify-content: space-between; align-items: center; gap: 12px; padding: 6px 8px;
    border: 0; border-radius: 6px; background: none; color: var(--text); font: inherit; font-size: 14px; overflow-wrap: anywhere; text-align: left; cursor: pointer; }
  .list [role="menuitem"]:is(:hover, :focus) { background: var(--hover); outline: none; }
  @media (max-width: 640px), (hover: none) { .list [role="menuitem"] { min-height: 44px; } }
</style>

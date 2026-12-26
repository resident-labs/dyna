<script lang="ts" module>
  // A session the mention list offers, with its muted status ("working · read spec.md", "starting", or none).
  export type Mentionable = { name: string; root: boolean; status: string; room?: boolean };
</script>

<script lang="ts">
  import { onMount, tick } from "svelte";
  import { MediaQuery } from "svelte/reactivity";
  import { call } from "../client.ts";
  import { profileRows } from "../profiles.ts";
  import { profileCommands, parsePrefix, commandProblem, type Command, type CommandContext } from "../composer-commands.ts";
  import Icon from "./Icon.svelte";
  import Avatar from "./Avatar.svelte";
  import Markdown from "./Markdown.svelte";
  import Modal from "./Modal.svelte";
  import { count, fileSize, type Quote } from "../feed.ts";
  import { maxFiles, type FileDraft } from "../attach.svelte.ts";
  import { filesSummary } from "../files-summary.ts";
  import { hue } from "../identity.ts";
  import { draftMentions, matchMentions, mentionToken } from "../mentions.ts";
  import { holdDrags } from "../viewport.ts";
  // Enter sends and Shift+Enter starts a new line. A touch screen has no Shift+Enter, so there Enter starts a new line
  // and the Send button sends. The action row keeps room for the attach and mention buttons.
  // A forwarded post waits above the text as in v1; the × or Escape removes it.
  // As in v1, an @word at the caret opens a list of sessions above the box: arrows move, Enter or Tab picks,
  // Escape closes. A DM passes no sessions, since the engine refuses mentions there.
  // Files wait above the text as chips, as in v1's tray; the paperclip, a paste or the picker adds them.
  // While a DM's session runs a turn, an empty draft's Send becomes a square Stop, as in T3 Code; a draft keeps Send, which
  // steers the turn.
  let { value = $bindable(""), placeholder, onsend, commandContext, quote, replacement, onundo, onunquote, sessions = [], files, sending = false, stop, thread = false, host, element = $bindable() }: {
    commandContext?: CommandContext;
    value?: string; placeholder: string; onsend: () => void; quote?: Quote; replacement?: Quote; onundo?: () => void; onunquote?: () => void; sessions?: Mentionable[]; files?: FileDraft; sending?: boolean;
    stop?: { label?: string; stopping: boolean; failed: boolean; run: () => void }; thread?: boolean; host?: string;
    element?: HTMLTextAreaElement;
  } = $props();
  let completions = $derived(!!commandContext || sessions.length > 0);
  let commands: Command[] = $state([]);
  let commandBusy = $state(false), commandError = $state("");
  let profilesLoaded = $state(false);
  async function loadProfiles() {
    await call("profile.list", {}).then(result => {
      commands = profileCommands(profileRows(result.profiles).sort((a, b) => b.inUse - a.inUse));
      profilesLoaded = true;
      commandError = "";
    }, () => { commandError = "The profiles did not load. Focus the message to retry."; });
  }
  onMount(() => { if (commandContext) void loadProfiles(); });
  let prefix = $derived(commandContext ? parsePrefix(value, commands) : undefined);
  let problem = $derived(prefix && !profilesLoaded ? commandError || "Loading profiles…" : commandContext ? commandProblem(value, commands, commandContext.dm) : "");
  // Context is a hint, not a validation failure: valid commands keep Send available.
  let commandHint = $derived(prefix && commandContext
    ? prefix.command
      ? commandContext.dm ? `Switch to ${prefix.command.name}` : `New ${prefix.command.name} session`
      : commandContext.dm ? "Switch this session to…" : "Start a new session with…"
    : "");
  async function submit() {
    if (!canSend) return;
    note = "";
    commandError = "";
    if (!prefix?.command || !commandContext) { onsend(); return; }
    commandBusy = true;
    const context = commandContext;
    await prefix.command.run(prefix.text, context).catch((error: unknown) => {
      commandError = context.dm ? "The profile did not change. Try again." : error instanceof Error ? error.message : "The session could not start. Try again.";
    });
    commandBusy = false;
  }
  let picker: HTMLInputElement | undefined = $state();
  // The line that names a refused file and why shows until the next add or send.
  let note = $state("");
  // A forwarded post's files count toward the engine's limit, so a post never carries more than it accepts.
  let forwarded = $derived(quote?.attachments.length ?? 0);
  let over = $derived((files?.items.length ?? 0) + forwarded - maxFiles);
  let empty = $derived(!value.trim() && !quote && !files?.items.length);
  let canSend = $derived(!commandBusy && !problem && (!prefix || !!prefix.command) && !sending && !files?.busy && over <= 0 && !empty);
  const extension = (name: string) => /\.([A-Za-z0-9]{1,6})$/.exec(name)?.[1].toUpperCase() ?? "FILE";
  // v1's order (attach.ts pastedFiles): the files, else file items, else an image from the async clipboard. Files win over
  // text, since Finder also puts the file name in text/plain; WebKitGTK may leave both empty for a screenshot.
  // The draft and its forwarded files are read before the clipboard wait, so a paste lands in the conversation it began in.
  async function paste(event: ClipboardEvent) {
    if (!files) return;
    const data = event.clipboardData, pasted = [...data?.files ?? []], draft = files, reserved = forwarded;
    if (!pasted.length) for (const item of data?.items ?? []) { const file = item.kind === "file" ? item.getAsFile() : null; if (file) pasted.push(file); }
    if (!pasted.length && data?.getData("text/plain")) return;
    event.preventDefault();
    if (!pasted.length) for (const item of await navigator.clipboard.read().catch(() => [])) {
      const type = item.types.find(kind => /^image\/(png|jpeg|gif|webp)$/.test(kind));
      if (type) pasted.push(new File([await item.getType(type)], `image.${type.split("/")[1]}`, { type }));
    }
    if (!pasted.length) return;
    const message = draft.add(pasted, reserved);
    if (draft === files) note = message;
  }
  // The picker and a drop on the center column add files here, so the note names what did not fit.
  export const addFiles = (list: Iterable<File>) => { if (files) note = files.add(list, forwarded); };
  let tray: HTMLUListElement | undefined = $state();
  // A picked image opens whole in the shared modal, before it goes.
  let preview = $state<{ url: string; name: string } | undefined>();
  let failedIds = new Set<number>();
  $effect(() => {
    if (!files) return;
    const failed = files.items.filter(item => item.state === "failed");
    const added = failed.find(item => !failedIds.has(item.id));
    failedIds = new Set(failed.map(item => item.id));
    if (added) void tick().then(() => tray?.querySelector(`[data-file-id="${added.id}"]`)?.scrollIntoView({ block: "nearest", inline: "nearest" }));
  });
  const openPreview = (url: string, name: string) => { preview = { url, name }; };
  const id = $props.id();
  const touch = new MediaQuery("pointer: coarse");
  let caret = $state(0), scrollTop = $state(0);
  let underlay: HTMLDivElement | undefined = $state();
  let names = $derived(new Set(sessions.map(session => session.name)));
  let mirror = $derived.by(() => {
    const invalid = prefix?.name && !prefix.command ? prefix.name.length + 1 : 0;
    const hits = names.size && value.includes("@") ? draftMentions(value, names).hits : [];
    if (!invalid && !hits.length) return;
    const parts: { text: string; name?: string; invalid?: boolean }[] = [];
    if (invalid) parts.push({ text: value.slice(0, invalid), invalid: true });
    let cursor = invalid;
    for (const { start, name } of hits) {
      if (start < cursor) continue;
      if (cursor < start) parts.push({ text: value.slice(cursor, start) });
      parts.push({ text: `@${name}`, name });
      cursor = start + name.length + 1;
    }
    // A div needs a glyph on the final empty line for its height to match the textarea.
    parts.push({ text: value.slice(cursor) + (value.endsWith("\n") ? "\u200b" : "") });
    return parts;
  });
  // The mirrored text scrolls in its own box to reserve exactly the same scrollbar gutter.
  $effect(() => { if (underlay) underlay.scrollTop = scrollTop; });
  // Escape closes the list until the next typed character, as in v1.
  let dismissed = $state(-1);
  let pick = $state(0);
  let token = $derived(sessions.length ? mentionToken(value, caret) : undefined);
  let mentionMatches = $derived(token && token.start !== dismissed
    ? matchMentions(sessions, token.query) : []);
  let commandMatches = $derived(prefix && dismissed !== 0 && caret <= prefix.name.length + 1 && !/\s/.test(value.slice(0, caret))
    ? commands.filter(command => command.trigger === prefix.trigger && command.name.startsWith(prefix.name)) : []);
  let matches = $derived(commandMatches.length ? commandMatches.map(command => ({ name: command.name, root: false, room: false, status: command.detail, hits: [] as number[] })) : mentionMatches);
  // A new query or a shorter list starts at the first row, so pick never points past the end.
  $effect(() => { void token?.query; void prefix?.name; void matches.length; pick = 0; });
  $effect(() => {
    const selected = matches.length ? `${id}-${pick}` : undefined;
    if (selected) void tick().then(() => document.getElementById(selected)?.scrollIntoView({ block: "nearest" }));
  });
  const dismiss = () => { dismissed = commandMatches.length ? 0 : token?.start ?? -1; };
  const track = () => { caret = element?.selectionStart ?? 0; };
  async function complete(name: string) {
    if (commandMatches.length) {
      const command = commandMatches.find(command => command.name === name)!;
      value = command.complete() + (prefix?.text ?? "");
      caret = command.complete().length;
      dismissed = 0;
      await tick();
      element?.setSelectionRange(caret, caret);
      return;
    }
    if (!token) return;
    // The pick replaces the whole word, also the part after the caret, and adds a space only when none follows.
    const rest = value.slice(caret).replace(/^[A-Za-z0-9._:-]*/, "");
    const text = /^\s/.test(rest) ? `@${name}` : `@${name} `, at = token.start + text.length + (/^\s/.test(rest) ? 1 : 0);
    value = value.slice(0, token.start) + text + rest;
    caret = at;
    await tick();
    element?.setSelectionRange(at, at);
  }
  function keydown(event: KeyboardEvent) {
    // keyCode 229 is a key that Safari sends while an input method composes.
    if (event.isComposing || event.keyCode === 229) return;
    if (matches.length && (event.key === "ArrowDown" || event.key === "ArrowUp")) {
      event.preventDefault();
      pick = (pick + (event.key === "ArrowDown" ? 1 : matches.length - 1)) % matches.length;
    } else if (matches.length && (event.key === "Tab" || (event.key === "Enter" && !event.shiftKey))) {
      event.preventDefault();
      void complete(matches[pick].name);
    } else if (event.key === "Escape" && (matches.length || quote)) {
      // The open list closes first, then the forwarded post goes.
      event.stopPropagation();
      if (matches.length) dismiss(); else onunquote?.();
    } else if (event.key === "Enter" && !event.shiftKey && !touch.current) {
      event.preventDefault();
      void submit();
    }
  }
</script>

<div class="composer" class:thread class:plain={!files} {@attach holdDrags}>
  {#if matches.length}
    <div class="mentions" class:profiles={commandMatches.length > 0} id="{id}-list" role="listbox" aria-label={commandMatches.length ? "Profiles" : "Sessions"}>
      <p class="head" aria-hidden="true">{commandMatches.length ? "Profiles" : "Sessions"}</p>
      {#each matches as session, i (session.name)}
        {@const everyone = !commandMatches.length && (["everyone", "council", "council-all"].includes(session.name))}
        <button type="button" id="{id}-{i}" class="option" class:active={i === pick} role="option" aria-selected={i === pick} tabindex="-1"
          onmousedown={event => event.preventDefault()} onmousemove={() => { pick = i; }} onclick={() => void complete(session.name)}>
          {#if everyone}<span class="group"><Icon name="people" size={18} /></span>
          {:else if !commandMatches.length}<Avatar kind={session.room ? "room" : "session"} name={session.name} root={session.root} size={24} />{/if}
          <span class="name" class:everyone style:--hue={hue(session.name)}>{#each session.name as char, index}{#if session.hits.includes(index)}<mark>{char}</mark>{:else}{char}{/if}{/each}</span>
          {#if session.status}<span class="status">{session.status}</span>{/if}
        </button>
      {/each}
    </div>
  {/if}
  {#if quote}<div class="quote"><p class="label"><Icon name="forward" size={14} /><span>Forwarding a post from <strong>{quote.author}</strong></span>
    <button type="button" aria-label="Remove forwarded post" title="Remove forwarded post" onclick={() => { onunquote?.(); element?.focus(); }}><Icon name="close" size={14} /></button></p>
    <div class="quoted"><Markdown text={quote.text} /></div>
    {#if quote.data !== undefined}<p class="files">Structured data included</p>{/if}
    {#if quote.attachments.length}<p class="files">{count(quote.attachments.length, "file")}: {quote.attachments.map(file => file.name).join(", ")}</p>{/if}
    {#if replacement}<p class="replaced" aria-live="polite"><span>Replaced the post from {replacement.author}.</span><button type="button" onclick={onundo}><Icon name="undo" size={14} />Undo</button></p>{/if}</div>{/if}
  {#if files?.items.length}
    {#if files.items.length >= 2}
      {@const parts = filesSummary(files.items).split(" · ")}
      <p class="file-summary">{#each parts as part, i}{#if i} · {/if}{#if part.endsWith("not saved")}<button type="button" onclick={() => tray?.querySelector(".failed")?.scrollIntoView({ block: "nearest", inline: "nearest", behavior: "smooth" })}>{part}</button>{:else}{part}{/if}{/each}</p>
    {/if}
    <ul class="tray" aria-label="Files" bind:this={tray}>{#each files.items as item (item.id)}
      <li class="chip" class:failed={item.state === "failed"} data-file-id={item.id}>
        {#if item.preview}<button type="button" class="thumbnail" aria-label="Preview {item.file.name}" onclick={() => openPreview(item.preview!, item.file.name)}><img src={item.preview} alt="" /></button>
        {:else}<span class="ext" aria-hidden="true">{extension(item.file.name)}</span>{/if}
        <span class="meta"><span class="file-name" title={item.file.name} aria-label={item.file.name}><span>{item.file.name.length > 8 ? item.file.name.slice(0, -8) : item.file.name}</span>{#if item.file.name.length > 8}<span>{item.file.name.slice(-8)}</span>{/if}</span>
          <span class="sub">{#if item.state === "failed"}Not saved · <button type="button" class="retry" onclick={() => files?.save(item.id)}>Retry</button>{:else if item.state === "saving"}Saving…{:else}{fileSize(item.file.size)}{/if}</span></span>
        <button type="button" class="remove" aria-label="Remove {item.file.name}" title="Remove {item.file.name}" onclick={() => files?.remove(item.id)}><Icon name="close" size={14} /></button>
      </li>{/each}</ul>
  {/if}
  {#if preview}<Modal title={preview.name} wide onclose={() => { preview = undefined; }}><img class="preview" src={preview.url} alt={preview.name} /></Modal>{/if}
  {#if note || over > 0}<p class="note" class:over={over > 0} role="status">{over > 0 ? `A post can carry ${maxFiles} files; remove ${over} to send.` : note}</p>{/if}
  {#if stop?.failed && empty}<p class="note" role="status">The stop did not reach the engine. Try again.</p>{/if}
  {#if commandHint}<p class="note" id="{id}-command" role="status">{commandHint}</p>{/if}
  {#if problem || commandError}<p class="note" id="{id}-problem" role="status">{problem || commandError}</p>{/if}
  <div class="inputline">
  {#if mirror}
    <div class="underlay" aria-hidden="true" bind:this={underlay}>{#each mirror as part}<span class:invalid={part.invalid} class:mention={part.name} class:everyone={["everyone", "council", "council-all"].includes(part.name ?? "")} style:--hue={part.name && hue(part.name)}>{part.text}</span>{/each}</div>
  {/if}
  <textarea class:mirrored={!!mirror} data-conversation-draft={commandContext ? "" : undefined} readonly={sending} disabled={commandBusy} aria-invalid={!!problem} aria-describedby={commandHint || problem || commandError ? [commandHint ? `${id}-command` : "", problem || commandError ? `${id}-problem` : ""].filter(Boolean).join(" ") : undefined} rows="2" aria-label={files ? "Message" : placeholder} bind:this={element} bind:value onkeydown={keydown} onpaste={paste} {placeholder}
    onscroll={() => { scrollTop = element?.scrollTop ?? 0; }} oninput={() => { dismissed = -1; track(); }} onclick={track} onkeyup={track} onblur={dismiss} onfocus={() => { dismissed = -1; if (commandContext && !profilesLoaded) void loadProfiles(); }}
    role={completions ? "combobox" : undefined} aria-autocomplete={completions ? "list" : undefined} aria-expanded={completions ? matches.length > 0 : undefined} aria-controls={matches.length ? `${id}-list` : undefined}
    aria-activedescendant={matches.length ? `${id}-${pick}` : undefined}></textarea>
  </div>
  <div class="actions">
    {#if files}
      <button type="button" class="attach" aria-label="Attach files" title="Attach files" onclick={() => picker?.click()}><Icon name="clip" /></button>
      <input bind:this={picker} type="file" multiple hidden onchange={event => { addFiles(event.currentTarget.files ?? []); event.currentTarget.value = ""; element?.focus(); }} />
    {/if}
    <span class="keys">Enter to send · Shift+Enter for a new line</span>
    {#if host}<span class="host">on {host}</span>{/if}
    {#if stop && empty}<button type="button" class="send stop" aria-label={stop.stopping ? "Stopping" : stop.label ?? "Stop"} title={stop.stopping ? "Stopping" : stop.label ?? "Stop"} disabled={stop.stopping}
      onclick={event => { stop.run(); if (!event.detail) element?.focus(); }}><Icon name="stop" /></button>
    {:else}<button type="button" class="send" aria-label={sending ? "Sending" : "Send"} title="Send" disabled={!canSend} onclick={() => { void submit(); element?.focus(); }}><Icon name="send" /></button>{/if}
  </div>
</div>

<style>
  .composer { position: relative; flex: none; width: min(100% - 32px, var(--feed-reading-width) - 32px); margin: 0 auto 16px; padding: 12px 14px 8px; border: 1px solid var(--line); border-radius: 12px; background: var(--raised); }
  /* The box border is the textarea's focus ring. */
  .composer.thread { width: min(100% - 32px, 736px); border-radius: 16px; box-shadow: 0 8px 24px var(--shadow-lg); }
  .composer:has(textarea:focus-visible) { border-color: var(--focus); box-shadow: 0 0 0 1px var(--focus); }
  /* A raised card over the feed at the box's top left, as Discord's mention list; v1's list spans the whole box. */
  .mentions { position: absolute; left: 0; bottom: calc(100% + 8px); z-index: 2; width: min(320px, 100%); padding: 4px;
    background: var(--raised); border: 1px solid var(--line); border-radius: 12px; box-shadow: 0 8px 24px var(--shadow-md); max-height: 45vh; overflow-y: auto; }
  .mentions.profiles { width: min(460px, 100%); }
  .profiles .status { white-space: normal; }
  .head { margin: 0; padding: 4px 8px 6px; color: var(--muted); font-size: 12px; font-weight: 600; }
  .option { all: unset; box-sizing: border-box; display: flex; align-items: center; gap: 8px; width: 100%; min-height: 36px; padding: 0 8px; border-radius: 6px; cursor: pointer; }
  .option.active { background: var(--selected); }
  @media (hover: none) { .option { min-height: 44px; } }
  .name { flex: none; font-weight: 600; font-size: 14px; color: oklch(var(--id-name) var(--hue)); }
  .group { display: grid; place-items: center; width: 24px; height: 24px; border-radius: 50%; background: color-mix(in srgb, var(--focus) 14%, transparent); color: var(--focus); }
  mark { color: inherit; background: color-mix(in srgb, currentColor 17%, transparent); }
  .option.active .everyone mark { background: color-mix(in srgb, currentColor 6%, transparent); }
  .status { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--muted); font-size: 12px; }
  /* v1's draft chip: a left rule in the focus color, the label, and the post folded to three lines. */
  .quote { margin-bottom: 8px; padding: 6px 10px; border: 1px solid var(--line); border-left: 3px solid var(--focus); border-radius: 6px; background: var(--sidebar); }
  .label { margin: 0; display: flex; align-items: center; gap: 6px; color: var(--muted); font-size: 12px; font-weight: 400; }
  .label span { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .label strong { color: var(--text); font-weight: 600; }
  .quote button { all: unset; display: grid; place-items: center; width: 24px; height: 24px; border-radius: 4px; color: var(--muted); cursor: pointer; }
  .quote button:hover { background: var(--hover); color: var(--text); }
  .quote button:focus-visible { outline: 2px solid var(--focus); outline-offset: 0; }
  @media (pointer: coarse) { .quote .label button { width: 44px; height: 44px; flex: none; } }
  .replaced { display: flex; align-items: center; gap: 8px; margin: 4px 0 0; color: var(--muted); font-size: 12px; }
  .replaced span { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .replaced button { display: inline-flex; align-items: center; gap: 4px; width: auto; height: auto; flex: none; color: var(--focus); }
  .quoted { display: -webkit-box; -webkit-line-clamp: 3; line-clamp: 3; -webkit-box-orient: vertical; overflow: hidden; color: var(--muted); font-size: 13px; overflow-wrap: anywhere; }
  .quoted :global(:is(p, ul, ol, pre, blockquote)) { margin: 0; }
  .quoted :global(:is(h1, h2, h3, h4, h5, h6)) { margin: 0; font-size: inherit; }
  .files { margin: 4px 0 0; color: var(--muted); font-size: 12px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .inputline { display: block; position: relative; }
  .underlay, textarea { white-space: pre-wrap; overflow-wrap: break-word; tab-size: 8; font: inherit; overflow-y: auto; }
  .underlay { position: absolute; inset: 0; pointer-events: none; }
  .mention { color: oklch(var(--id-name) var(--hue)); }
  .everyone { color: var(--focus); }
  .invalid { text-decoration: underline wavy var(--danger); text-underline-offset: 4px; }
  textarea { display: block; width: 100%; padding: 0; border: 0; background: none; color: inherit; resize: none; field-sizing: content; min-height: 3em; max-height: 40vh; overscroll-behavior: contain; }
  textarea.mirrored { position: relative; color: transparent; caret-color: var(--text); }
  textarea.mirrored::selection { background: color-mix(in srgb, var(--focus) 35%, transparent); color: transparent; }
  /* iOS zooms into a field under 16 px when it takes focus. */
  @media (pointer: coarse) { textarea, .underlay { font-size: 16px; } }
  /* A phone keeps most of its screen for the feed: the box grows to a quarter of the visible height, then scrolls; the file
     tray scrolls too. Coarse pointers count, so a phone turned sideways gets this too, and vh would ignore the keyboard. */
  @media (max-width: 640px), (pointer: coarse) {
    textarea { max-height: calc(var(--app-height, 100dvh) * 0.25); }
  }
  textarea:focus-visible { outline: none; }
  textarea::placeholder { color: var(--muted); }
  .actions { display: flex; align-items: center; gap: 8px; margin-top: 4px; }
  .keys { flex: 1; }
  .file-summary { margin: 0 0 6px; color: var(--muted); font-size: 12px; }
  .file-summary button { all: unset; color: var(--danger); cursor: pointer; }
  .tray { display: flex; gap: 8px; overflow-x: auto; scroll-snap-type: x mandatory; margin: 0 0 8px; padding: 0; list-style: none; touch-action: pan-x; }
  .chip { box-sizing: border-box; display: flex; align-items: center; gap: 8px; flex: 0 0 min(280px, 100% - 40px); height: 56px; padding: 7px; border: 1px solid var(--line); border-radius: 8px; background: var(--sidebar); scroll-snap-align: start; }
  .thumbnail, .ext { flex: none; width: 40px; height: 40px; border-radius: 6px; }
  .thumbnail { padding: 0; border: 0; cursor: pointer; overflow: hidden; }
  .thumbnail img { display: block; width: 100%; height: 100%; object-fit: cover; }
  .ext { display: grid; place-items: center; background: var(--raised); color: var(--muted); font: 600 10.5px var(--mono); }
  .meta { display: flex; flex: 1; flex-direction: column; min-width: 0; line-height: 1.3; }
  .file-name { display: flex; min-width: 0; font-size: 13px; white-space: nowrap; }
  .file-name span:first-child { overflow: hidden; text-overflow: ellipsis; }
  .file-name span:nth-child(2) { flex: none; }
  .sub { color: var(--muted); font-size: 12px; white-space: nowrap; }
  .failed .sub { color: var(--danger); }
  .retry { all: unset; cursor: pointer; color: inherit; text-decoration: underline; border-radius: 3px; }
  .retry:focus-visible, .file-summary button:focus-visible { outline: 2px solid var(--focus); outline-offset: 2px; }
  .preview { display: block; max-width: 100%; max-height: calc(100dvh - 160px); margin: auto; object-fit: contain; }
  .note { margin: 0 0 8px; color: var(--muted); font-size: 12px; }
  .note.over { color: var(--danger); }
  /* The key hint shows only while the empty message box has focus. */
  .keys { font-size: 12px; color: var(--muted); visibility: hidden; }
  .composer:has(textarea:focus:placeholder-shown) .keys { visibility: visible; }
  /* The mock's quiet "on omarchy": the key hint's size and color. */
  .host { font-size: 12px; color: var(--muted); }
  @media (pointer: coarse) {
    .composer { display: grid; grid-template-columns: 40px minmax(0, 1fr) 40px; align-items: center; padding: 8px 10px; }
    .quote, .tray, .file-summary, .note, .mentions { grid-column: 1 / -1; }
    .note.over { grid-row: 5; margin: 4px 0 0; }
    .inputline { display: flex; align-items: center; gap: 6px; min-width: 0; grid-column: 2; grid-row: 4; }
    textarea::placeholder { white-space: nowrap; text-overflow: ellipsis; }
    textarea, .underlay { padding: 8px 0; }
    textarea { min-width: 0; flex: 1; min-height: 40px; }
    .actions { display: contents; }
    .actions .attach { grid-column: 1; grid-row: 4; }
    .actions .send { grid-column: 3; grid-row: 4; }
    .composer .keys, .composer .host { display: none; }
  }
  /* With a mouse the empty box is one row too: attach, the text, the hints and Send. The text grows upward from it, and
     the buttons stay on its last line. */
  @media not (pointer: coarse) {
    .composer { display: grid; grid-template-columns: 32px minmax(0, 1fr) auto auto 32px; align-items: end; column-gap: 8px; padding: 8px 10px; }
    .quote, .tray, .file-summary, .note, .mentions { grid-column: 1 / -1; }
    /* The input's row comes last by order, not by a row number, so any count of notes, a quote and a tray stay above it. */
    .inputline { grid-column: 2; order: 2; }
    textarea { min-height: 32px; }
    textarea, .underlay { padding: 5px 0; }
    .actions { display: contents; }
    .actions .attach { grid-column: 1; order: 1; }
    .actions .keys { grid-column: 3; order: 3; line-height: 32px; white-space: nowrap; }
    .actions .host { grid-column: 4; order: 4; line-height: 32px; white-space: nowrap; }
    .actions .send { grid-column: 5; order: 5; }
    /* The key hint takes no room until it shows, so a draft has the whole line. */
    .composer .keys { display: none; }
    .composer:has(textarea:focus:placeholder-shown) .keys { display: block; }
  }
  /* A text-only conversation has no attachment slot. */
  .plain .inputline { grid-column: 1 / 3; padding-left: 4px; }
  @media (max-width: 540px) { .plain:has(textarea:focus:placeholder-shown) .keys { display: none; } }
  .actions button, .remove { display: grid; place-items: center; flex: none; width: 32px; height: 32px; border: 0; border-radius: 8px; cursor: pointer; }
  .attach, .remove { background: none; color: var(--muted); }
  .remove { width: 24px; height: 24px; border-radius: 6px; }
  .attach:hover, .remove:hover { background: var(--hover); color: var(--text); }
  @media (hover: none) { .attach { width: 40px; height: 40px; } }
  @media (pointer: coarse) { .remove { width: 44px; height: 44px; } .retry { min-height: 44px; margin-block: -14px; display: inline-flex; align-items: center; } }
  @media (pointer: coarse) { .plain .send { width: 40px; height: 40px; } }
  .send { background: var(--focus); color: var(--bg); }
  .send:disabled { background: var(--selected); color: var(--muted); cursor: default; }
  /* Stop is there while the session works, not a call to act: an outlined square in the text color, firm on hover. */
  .stop { background: none; color: var(--text); box-shadow: inset 0 0 0 1px var(--firm); }
  .stop:hover:not(:disabled) { background: var(--hover); }
  .stop:disabled { background: none; color: var(--muted); }
  /* A press answers at once: the button gives under the finger before the post shows. */
  .actions button { transition: background-color 150ms, transform 100ms ease-out; }
  .send:not(.stop):hover:not(:disabled) { filter: brightness(1.1); }
  .actions button:active:not(:disabled) { transform: scale(0.9); }
  @media (prefers-reduced-motion: reduce) { .actions button { transition: none; } .actions button:active:not(:disabled) { transform: none; } }
  .stop :global(svg) { fill: currentColor; }
  .actions button:focus-visible, .remove:focus-visible { outline: 2px solid var(--focus); outline-offset: 2px; }
</style>

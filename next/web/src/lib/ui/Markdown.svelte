<script lang="ts" module>
  import { createContext } from "svelte";
  import DOMPurify from "dompurify";
  import InlineVisual from "./InlineVisual.svelte";
  import { messageBlocks, parse, renderOnce, showMentions, showTextLinks } from "../markdown.ts";
  import { namesUser } from "../mentions.ts";
  import { withCopyButtons } from "../codeCopy.ts";
  import { highlight } from "../highlight.ts";
  import { hue } from "../identity.ts";
  import { paths } from "./Icon.svelte";
  // The open room's sessions and the other rooms, each as id by name, and how a link to one opens: inside the app, like any session link.
  export type MentionLinks = { room: string; sessions: ReadonlyMap<string, string>; rooms: ReadonlyMap<string, string>; open: (event: MouseEvent, href: string) => void };
  import type { MessageSource } from "../shared.ts";
  export const [pathLinks, setPathLinks] = createContext<(path: string, source: MessageSource) => void>();
  export const [mentionLinks, setMentionLinks] = createContext<() => MentionLinks>();
  // Links in posts open in a new tab without access to this page.
  DOMPurify.addHook("afterSanitizeAttributes", node => {
    if (node instanceof HTMLAnchorElement) {
      node.target = "_blank";
      node.rel = "noopener noreferrer";
    }
  });
  // Markdown from any author is sanitized before it reaches the page. Parse turns each image into a link, so no img appears.
  const render = renderOnce(text => withCopyButtons(DOMPurify.sanitize(parse(text), { FORBID_TAGS: ["img"], FORBID_ATTR: ["data-mention", "data-shared-path"] }), paths.copy));
  // One listener covers every code block and name. A check confirms a successful copy in place.
  const resets = new WeakMap<HTMLButtonElement, ReturnType<typeof setTimeout>>();
  function flash(button: HTMLButtonElement, copied: boolean) {
    clearTimeout(resets.get(button));
    button.querySelector("path")?.setAttribute("d", copied ? paths.check : paths.warning);
    button.setAttribute("aria-label", copied ? "Copied" : "Could not copy");
    resets.set(button, setTimeout(() => {
      button.querySelector("path")?.setAttribute("d", paths.copy);
      button.setAttribute("aria-label", "Copy code");
    }, 1500));
  }
  function clicks(node: HTMLElement, options: { links: () => MentionLinks; openPath: (path: string) => void }) {
    const { links, openPath } = options;
    const onClick = (event: MouseEvent) => {
      const path = event.target instanceof Element ? event.target.closest<HTMLAnchorElement>("a[data-shared-path]") : null;
      if (path && !event.button && !event.metaKey && !event.ctrlKey && !event.shiftKey) { event.preventDefault(); openPath(path.dataset.sharedPath!); return; }
      const mention = event.target instanceof Element ? event.target.closest<HTMLAnchorElement>("a[data-mention]") : null;
      if (mention) { links().open(event, mention.href); return; }
      const button = event.target instanceof Element ? event.target.closest("button.code-copy") : null;
      const pre = button?.closest(".code-block")?.querySelector("pre");
      if (!(button instanceof HTMLButtonElement) || !pre) return;
      navigator.clipboard.writeText(pre.textContent ?? "").then(
        () => flash(button, true),
        () => flash(button, false),
      );
    };
    node.addEventListener("click", onClick);
    return { destroy: () => node.removeEventListener("click", onClick) };
  }
</script>

<script lang="ts">
  // A file preview is not chat, so it disables app-specific autolinks.
  let { text, rhythm, mentions = true, references = true, source, elsewhere = false }: { text: string; rhythm?: "thread"; mentions?: boolean; references?: boolean; source?: MessageSource; elsewhere?: boolean } = $props();
  const links = mentionLinks();
  const openPath = pathLinks();
  // In a post from another room, @user is not for the owner.
  let toOwner = $derived(source?.from.kind === "session" && !elsewhere && namesUser(text));
  let blocks = $derived((references ? messageBlocks(text) : [{ markdown: text }]).map(block => {
    if (!("markdown" in block)) return block;
    const parts = render(block.markdown);
    const mentioned = parts.length === 1 ? parts[0] : showMentions(parts, links().room, mentions ? links().sessions : undefined, links().rooms, toOwner);
    return { prose: showTextLinks(mentioned, { room: source ? links().room : undefined, references }) };
  }));
  let container: HTMLDivElement;
  $effect(() => {
    blocks;
    // The page's CSP refuses style attributes in markup, so each name takes its hue here, before the first paint.
    for (const name of container.querySelectorAll<HTMLElement>("a[data-mention]")) name.style.setProperty("--hue", String(hue(name.dataset.mention ?? "")));
    const codeBlocks = container.querySelectorAll<HTMLElement>("pre code[class*='language-']");
    for (const block of codeBlocks) {
      const language = [...block.classList].find(name => name.startsWith("language-"))?.slice(9) ?? "";
      const source = block.textContent ?? "";
      void highlight(source, language).then(result => {
        if (block.isConnected && block.textContent === source) block.innerHTML = DOMPurify.sanitize(result);
      });
    }
  });
</script>

<div class="markdown" class:thread={rhythm === "thread"} bind:this={container} use:clicks={{ links, openPath: path => { if (source) openPath(path, source); } }}>
  {#each blocks as block}
    {#if "prose" in block}{@html block.prose}
    {:else if block.html === undefined}<div class="pending" role="status">Preparing visual…</div>
    {:else}{#key block.html}<InlineVisual html={block.html} title={block.title} />{/key}{/if}
  {/each}
</div>

<style>
  .pending { color: var(--muted); font-size: 13px; padding: 8px 0; }
  .markdown { overflow-wrap: anywhere; line-height: 1.45; }
  .markdown :global(:is(p, ul, ol, table, pre, blockquote, .code-block)) { margin: 0 0 8px; }
  .markdown :global(:is(p, ul, ol, table, pre, blockquote, .code-block):last-child) { margin-bottom: 0; }
  .thread :global(:is(p, ul, ol, table, pre, blockquote, .code-block)) { margin-bottom: 10px; }
  .thread :global(li + li) { margin-top: 4px; }
  .thread :global(:is(p, ul, ol, table, pre, blockquote, .code-block):last-child) { margin-bottom: 0; }
  /* The type scale: post text is 15 px, a title 16 and a head 18. A heading is no larger than a section header. */
  .markdown :global(:is(h1, h2, h3, h4, h5, h6)) { margin: 8px 0 4px; font-size: 15px; font-weight: 600; line-height: 1.25; }
  .thread :global(:is(h1, h2, h3, h4, h5, h6)) { margin: 20px 0 6px; }
  .markdown :global(h1) { font-size: 18px; }
  .markdown :global(h2) { font-size: 16px; }
  .markdown :global(:is(h1, h2, h3, h4, h5, h6):first-child) { margin-top: 0; }
  /* A code block uses the thread's pre look and wraps, so it never scrolls sideways. */
  .markdown :global(pre) { padding: 8px 12px; border-radius: 6px; background: var(--sidebar); white-space: pre-wrap; overflow-wrap: anywhere; font: 12.5px/1.45 var(--mono); }
  /* Keep the copy control over the block without covering code or changing its height. */
  .markdown :global(.code-block) { position: relative; }
  .markdown :global(.code-head) { position: absolute; top: 4px; right: 4px; }
  .markdown :global(.code-block > pre) { padding-right: 32px; }
  .markdown :global(.code-copy) { display: grid; place-items: center; width: 24px; height: 24px; padding: 0; border: 0; border-radius: 6px; background: var(--sidebar); color: var(--muted); font: inherit; font-size: 12.5px; opacity: 0; }
  .markdown :global(.code-block:hover .code-copy), .markdown :global(.code-copy:focus-visible) { opacity: 1; }
  .markdown :global(.code-copy:hover) { color: var(--text); background: var(--hover); }
  .markdown :global(.code-copy:focus-visible) { outline: 2px solid var(--focus); outline-offset: 0; }
  @media (hover: none) {
    .markdown :global(.code-block > pre) { padding-right: 48px; }
    .markdown :global(.code-copy) { width: 40px; height: 40px; opacity: 1; }
  }
  /* A table is capped at the text width. Its cells wrap, and only a table that still cannot fit scrolls in its own block. */
  .markdown :global(table) { display: block; max-width: 100%; overflow-x: auto; border-collapse: collapse; }
  .markdown :global(:is(th, td)) { padding: 6px 12px; text-align: left; overflow-wrap: break-word; }
  .markdown :global(th) { font-weight: 600; border-bottom: 1px solid var(--line); }
  .markdown :global(tr + tr > :is(th, td)) { border-top: 1px solid var(--line); }
  .markdown :global(code) { font: 13px var(--mono); font-variant-ligatures: none; }
  .markdown :global(blockquote) { padding-left: 10px; border-left: 2px solid var(--line); color: var(--muted); }
  .markdown :global(a) { color: var(--focus); }
  /* A link without an address, one the sanitizer or showTextLinks refused, goes nowhere, so it reads as its text. */
  .markdown :global(a:not([href])) { color: inherit; }
  .markdown :global(a[data-shared-path]) { font: inherit; text-decoration: none; }
  .markdown :global(a[data-shared-path]:hover) { text-decoration: underline; }
  /* A name in the text, as in Discord: its session's color on a soft tint. It stays inline, so it wraps with the text and never changes a line's height. */
  .markdown :global([data-mention]) { padding: 0 2px; border-radius: 6px; background: oklch(var(--id-face) var(--hue) / var(--id-alpha)); color: oklch(var(--id-name) var(--hue)); font-weight: 600; text-decoration: none; box-decoration-break: clone; }
  .markdown :global(:is([data-mention="everyone"], [data-mention^="council"]:not(a))) { color: var(--focus); background: color-mix(in srgb, var(--focus) 14%, transparent); }
  .markdown :global(span[data-mention="user"]) { color: var(--attention); background: color-mix(in srgb, var(--attention) 14%, transparent); }
  .markdown :global(a[data-mention]:focus-visible) { outline: 2px solid var(--focus); outline-offset: 0; }
  @media (hover: hover) { .markdown :global(a[data-mention]:hover) { background: oklch(var(--id-face) var(--hue) / calc(var(--id-alpha) * 2)); } }
</style>

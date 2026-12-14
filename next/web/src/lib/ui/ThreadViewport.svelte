<script lang="ts">
  import { onMount, type Snippet } from "svelte";
  import { on } from "svelte/events";
  let { onmount, atBottom = $bindable(true), onscroll, onresize, children }: {
    onmount?: (node: HTMLDivElement) => void; atBottom?: boolean; onscroll?: () => void; onresize?: () => void; children: Snippet;
  } = $props();
  let scroller: HTMLDivElement, content: HTMLDivElement;
  let lastTop = 0, clicked = -Infinity;
  const gap = () => scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight;
  // Scrolling up leaves the end at once, so new content never pulls the owner back; coming near it again follows it.
  // Only a move up leaves it: a scroll event reports the thread's own move to the end a frame late, and what was added
  // in that frame (a sent message and its Working line are over 80 px) is a gap the owner did not make.
  function scrolled() {
    if (scroller.scrollTop < lastTop) atBottom = gap() < 2;
    else if (gap() < 80) atBottom = true;
    lastTop = scroller.scrollTop;
    onscroll?.();
  }
  // The thread stays at its end as it grows or the composer resizes. A fold the owner opens stays where it was clicked.
  function resized() {
    if (atBottom && performance.now() - clicked > 200) { scroller.scrollTop = scroller.scrollHeight; lastTop = scroller.scrollTop; }
    else if (atBottom) atBottom = gap() < 80;
    clicked = -Infinity;
    onresize?.();
  }
  onMount(() => {
    onmount?.(scroller);
    // A queued scroll can fire on the detached element after bind:this has cleared.
    const stopScroll = on(scroller, "scroll", scrolled);
    const sizes = new ResizeObserver(resized);
    sizes.observe(scroller);
    sizes.observe(content);
    return () => { stopScroll(); sizes.disconnect(); };
  });
</script>

<div class="thread" bind:this={scroller}>
  <div class="body" bind:this={content} onclickcapture={() => { clicked = performance.now(); }}>
    {@render children()}
  </div>
  {#if !atBottom}<div class="latest-bar"><button class="latest" onclick={() => scroller.scrollTo({ top: scroller.scrollHeight, behavior: "smooth" })}>Jump to latest</button></div>{/if}
</div>

<style>
  /* The gutter on both edges keeps the column centered over the composer, with or without a classic scrollbar. */
  .thread { flex: 1; min-height: 0; overflow-y: auto; scrollbar-gutter: stable both-edges; }
  .body { display: flex; flex-direction: column; gap: 12px; max-width: 784px; margin: auto; padding: 16px 24px; }
  /* Sticky inside the scroller and without height, so it centers on the column and changes no scroll length. */
  .latest-bar { position: sticky; bottom: 8px; display: flex; justify-content: center; height: 0; }
  .latest { flex: none; height: 28px; padding: 0 12px; transform: translateY(-100%); border: 1px solid var(--line); border-radius: 6px; background: var(--raised); color: var(--text); font-size: 13px; font-weight: 500; cursor: pointer; font-family: inherit; }
  .latest:hover { background: var(--hover); }
  .latest:focus-visible { outline: 2px solid var(--focus); }
  @media (max-width: 600px) { .thread { scrollbar-gutter: stable; } .body { padding: 12px 16px; } }
  @media (pointer: coarse) { .latest { height: 40px; } }
</style>

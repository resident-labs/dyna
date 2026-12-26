<script lang="ts">
  import { onMount, type Snippet } from "svelte";
  import { on } from "svelte/events";
  let { onmount, atBottom = $bindable(true), onscroll, onresize, children }: {
    onmount?: (node: HTMLDivElement) => void; atBottom?: boolean; onscroll?: () => void; onresize?: () => void; children: Snippet;
  } = $props();
  let scroller: HTMLDivElement, content: HTMLDivElement;
  let lastTop = 0, clicked = -Infinity;
  // Closing a long detail near the end can leave less than a screen below the tap.
  // Keep just enough space to prevent scrollTop being clamped. Give it back as the reader scrolls up.
  let heldTop = $state(0);
  function clickedBody(event: MouseEvent) {
    clicked = performance.now();
    if (event.target instanceof Element && event.target.closest("details[open] > summary, button[aria-expanded=true]")) {
      heldTop = scroller.scrollTop;
    }
  }
  // Measure the real end, not the temporary space after it.
  const gap = () => content.offsetHeight - scroller.scrollTop - scroller.clientHeight;
  // Scrolling up leaves the end at once, so new content never pulls the owner back; coming near it again follows it.
  // Only a move up leaves it: a scroll event reports the thread's own move to the end a frame late, and what was added
  // in that frame (a sent message and its Working line are over 80 px) is a gap the owner did not make.
  function scrolled() {
    if (scroller.scrollTop < lastTop) atBottom = gap() < 2;
    else if (gap() < 80) atBottom = true;
    lastTop = scroller.scrollTop;
    if (heldTop) heldTop = Math.min(heldTop, lastTop);
    onscroll?.();
  }
  // The thread stays at its end as it grows or the composer resizes. A fold the owner opens stays where it was clicked.
  function resized() {
    if (heldTop && content.offsetHeight >= heldTop + scroller.clientHeight) heldTop = 0;
    if (atBottom && performance.now() - clicked > 200) { scroller.scrollTop = scroller.scrollHeight; lastTop = scroller.scrollTop; }
    else atBottom = gap() < (atBottom ? 80 : 2);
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
  <div style:min-height={heldTop ? `calc(100% + ${heldTop}px)` : undefined}>
    <div class="body" bind:this={content} onclickcapture={clickedBody}>
      {@render children()}
    </div>
  </div>
</div>
{#if !atBottom}<div class="latest-bar"><button class="latest" onclick={() => scroller.scrollTo({ top: scroller.scrollHeight, behavior: "smooth" })}>Jump to latest</button></div>{/if}

<style>
  /* The gutter on both edges keeps the column centered over the composer, with or without a classic scrollbar. */
  .thread { flex: 1; min-height: 0; overflow-y: auto; scrollbar-gutter: stable both-edges; }
  .body { display: flex; flex-direction: column; gap: 12px; max-width: 784px; margin: auto; padding: 16px 24px; }
  /* Float over the column on desktop; reserve a row beside the composer on touch screens. */
  .latest-bar { position: relative; bottom: 8px; display: flex; justify-content: center; height: 0; }
  .latest { flex: none; height: 28px; padding: 0 12px; transform: translateY(-100%); border: 1px solid var(--line); border-radius: 6px; background: var(--raised); color: var(--text); font-size: 13px; font-weight: 500; cursor: pointer; font-family: inherit; }
  .latest:hover { background: var(--hover); }
  .latest:focus-visible { outline: 2px solid var(--focus); }
  @media (max-width: 600px) { .thread { scrollbar-gutter: stable; } .body { padding: 12px 16px; } }
  @media (pointer: coarse) {
    .latest-bar { bottom: 0; height: 44px; flex: none; }
    .latest { height: 44px; transform: none; }
  }
</style>

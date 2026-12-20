<script lang="ts">
  import type { Snippet } from "svelte";
  import MediaText from "./MediaText.svelte";
  import MediaFile from "./MediaFile.svelte";
  import MediaOffice from "./MediaOffice.svelte";
  import { isOfficeKind, mediaKind, mediaSrc, type MediaItem } from "../media.ts";
  import { sharedFolder, parentPath } from "../shared.ts";
  let { item, rendered, image, onclose }: { item: MediaItem; rendered: boolean; image?: Snippet; onclose?: () => void } = $props();
  const showFolder = sharedFolder();
  let src = $derived(mediaSrc(item)), kind = $derived(mediaKind(item.file));
  let folder = $derived(item.sharedPath !== undefined ? parentPath(item.sharedPath) : undefined);
  let uncheckedShared = $derived(item.sharedPath !== undefined && item.available === undefined);
  // Only frames hide HTTP failures. Images and videos report their own errors.
  let probe = $derived(uncheckedShared && rendered && (kind === "html" || kind === "svg" || (kind === "pdf" && navigator.pdfViewerEnabled)));
  let failed = $state(false), ready = $state<string>();
  $effect(() => {
    const url = src;
    failed = false;
    ready = undefined;
    if (!probe) return;
    const controller = new AbortController();
    void fetch(url, { signal: controller.signal, headers: { Range: "bytes=0-0" } }).then(response => {
      if (!controller.signal.aborted) { failed = !response.ok && response.status !== 416; ready = url; }
      void response.body?.cancel();
    }, () => { if (!controller.signal.aborted) { failed = true; ready = url; } });
    return () => controller.abort();
  });
</script>
      {#if probe && ready !== src}<div class="error">Loading…</div>
      {:else if failed || item.available === false}<div class="error">The file did not load. {#if folder !== undefined}<button onclick={() => showFolder(folder!)}>Show in folder</button>{/if}</div>
      {:else if kind === "video"}
        {#key src}<video {src} controls preload="metadata" autoplay onerror={() => failed = true}></video>{/key}
      {:else if kind === "image"}
        {#if image}{@render image()}{:else}<img {src} alt={item.file.name} onerror={() => failed = true} />{/if}
      {:else if (kind === "html" || kind === "svg") && rendered}
        {#key src}
          <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
          <iframe class:drawing={kind === "svg"} tabindex={kind === "svg" ? -1 : undefined} {src} title={item.file.name} sandbox="allow-scripts" referrerpolicy="no-referrer"></iframe>
        {/key}
      {:else if kind === "pdf" && navigator.pdfViewerEnabled}
        <!-- The browser's viewer refuses a sandbox attribute. The file route's own sandbox header still applies to anything that is not a PDF. -->
        {#key src}<iframe {src} title={item.file.name} referrerpolicy="no-referrer"></iframe>{/key}
      {:else if isOfficeKind(kind)}
        {#key src}<MediaOffice file={item.file} {src} {kind} onfolder={folder !== undefined ? () => showFolder(folder!) : undefined} {onclose} />{/key}
      {:else if kind === "file" || kind === "pdf"}
        <MediaFile file={item.file} {src} reason="No preview for this file." />
      {:else}
        {#key src}<MediaText file={item.file} {src} {kind} {rendered} onfolder={folder !== undefined ? () => showFolder(folder!) : undefined} />{/key}
      {/if}
<style>
  img, video { display: block; max-width: 100%; max-height: 100%; object-fit: contain; }
  iframe { display: block; width: 100%; height: 100%; border: 0; }
  iframe.drawing { color-scheme: light; pointer-events: none; }
  .error { padding: 24px; color: var(--muted); font-size: 13px; }
  .error button { padding: 0; border: 0; background: none; color: var(--focus); font: inherit; text-decoration: underline; cursor: pointer; }
</style>

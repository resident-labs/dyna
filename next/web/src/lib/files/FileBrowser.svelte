<script lang="ts" module>
  export type { FileRequest } from "./browser.ts";
</script>

<script lang="ts">
  import { onMount } from "svelte";
  import MediaViewer from "../ui/MediaViewer.svelte";
  import FileList from "./FileList.svelte";
  import { previewFiles, readDirectory, resolveFiles, type FileRequest, type Listing, type Preview } from "./browser.ts";

  let { request, room, onclose, onjump }: {
    request: FileRequest; room: string; onclose: () => void; onjump?: (key: string) => void;
  } = $props();
  let folder = $state<string>(), restore = $state<string>();
  let listing = $state.raw<Listing>(), preview = $state.raw<Preview>();
  let failed = $state(false), attempt = $state(0), showList = $state(false);
  onMount(() => {
    const opener = document.activeElement;
    return () => { if (opener instanceof HTMLElement && opener.isConnected) opener.focus(); };
  });
  $effect(() => {
    attempt;
    const controller = new AbortController();
    const { signal } = controller;
    const directory = folder;
    const result = directory === undefined ? resolveFiles(room, request, signal)
      : readDirectory(room, directory, signal).then(entries => ({ folder: directory, entries }));
    listing = undefined; failed = false;
    // A quick size probe shouldn't flash a folder dialog before the preview.
    const timer = setTimeout(() => { showList = true; }, 150);
    void result.then(value => {
      if (signal.aborted) return;
      clearTimeout(timer);
      if ("items" in value) preview = value;
      else { listing = value; showList = true; }
    }, () => { if (!signal.aborted) failed = true; });
    return () => { controller.abort(); clearTimeout(timer); };
  });
</script>

{#if preview}
  <MediaViewer {...preview} {room} name={() => ""} root={() => false} loadVisual={async () => []} {onclose}
    onjump={onjump && "source" in request ? () => onjump(request.source.key) : undefined}
    onback={listing ? path => { restore = path; preview = undefined; } : undefined} />
{:else if failed || showList}
  <FileList {listing} {failed} {restore} path={folder ?? ("path" in request ? request.path : "")} {onclose} onretry={() => attempt++}
    onnavigate={path => { restore = undefined; folder = path; }}
    onpreview={path => { preview = previewFiles(room, listing!.folder, listing!.entries, path); }} />
{/if}

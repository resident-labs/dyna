<script lang="ts">
  import { setSharedFolder, sharedMedia } from "../src/lib/shared.ts";
  import { setSessionLabels } from "../src/lib/ui/Avatar.svelte";
  import MediaViewer from "../src/lib/ui/MediaViewer.svelte";
  import PostAttachments from "../src/lib/ui/PostAttachments.svelte";
  setSessionLabels(() => new Map());
  setSharedFolder(() => {});
  const files = ["wide.png", "tall.png", "example.ts", "page.html", "demo.mp4"];
  let count = $state(0);
  let items = $derived(files.map(key => sharedMedia("room", key, {key, at: new Date(count).toISOString(), from:{kind:"owner"}})));
  let thumbs = $state(false);
</script>
<svelte:window onmessage={event => { if (event.data === "update") count++; if (event.data === "thumb") thumbs = !thumbs; }} />
{#if thumbs}
  {#key count}<PostAttachments attachments={[{...items[0].file, sha256:"thumb"}]} room="room" onmedia={() => {}} />{/key}
{:else}
  <MediaViewer {items} initial={0} name={() => ""} root={() => false} room="room" onclose={() => {}} />
{/if}

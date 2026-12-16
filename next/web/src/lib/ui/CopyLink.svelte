<script lang="ts">
  import { onDestroy } from "svelte";
  let { link, label = "Copy link", disabled = false }: { link: string; label?: string; disabled?: boolean } = $props();
  let copied = $state("");
  let timer: ReturnType<typeof setTimeout> | undefined;
  // On plain HTTP the clipboard may be missing altogether.
  function copy() {
    clearTimeout(timer);
    Promise.resolve().then(() => navigator.clipboard.writeText(link)).then(() => { copied = "Copied"; }, () => { copied = "Could not copy"; })
      .finally(() => { timer = setTimeout(() => { copied = ""; }, 2000); });
  }
  onDestroy(() => clearTimeout(timer));
</script>

<button type="button" class="btn" {disabled} onclick={copy} aria-live="polite">{copied || label}</button>

<script lang="ts">
 import { onMount } from "svelte";
 import { stream } from "../src/lib/stream.ts";
 import { setSessionLabels } from "../src/lib/ui/Avatar.svelte";
 import { setSharedFolder } from "../src/lib/shared.ts";
 import ConfirmHost from "../src/lib/ui/ConfirmHost.svelte";
 import RunGraph from "../src/lib/workflows/RunGraph.svelte";
 import { RoomStore } from "../src/lib/room.svelte.ts";
 import { setMentionLinks, setPathLinks } from "../src/lib/ui/Markdown.svelte";
 const store = new RoomStore("r");
 setMentionLinks(() => ({ room: "r", sessions: new Map(), open: event => event.preventDefault() }));
 setPathLinks(() => {});
 setSessionLabels(() => new Map());
 setSharedFolder(() => {});
 const query = new URLSearchParams(location.search);
 const operate = !query.has("readonly");
 onMount(() => { if (query.has("live")) return stream(undefined, () => 0, event => store.apply(event)); });
</script>
<ConfirmHost />
<RunGraph {store} run="wf-inbox" {operate} terminal={query.has("terminal")} onclose={() => {}} clock={() => Date.parse("2026-11-13T09:30:00Z")} />

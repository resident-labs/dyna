<script lang="ts">
 import RunGraph from "../src/lib/ui/RunGraph.svelte";
 import { RoomStore } from "../src/lib/room.svelte.ts";
 const store = new RoomStore("r");
</script>
<RunGraph {store} run="wf-inbox" operate={true} onclose={() => {}} clock={() => Date.parse("2026-11-13T09:30:00Z")} />

<script lang="ts">
  import SplitPane from './SplitPane.svelte';
  let collapsed = $state(false);
</script>

<button onclick={() => collapsed = !collapsed}>Toggle pane</button>
<SplitPane storageKey="archive:cross-tab" ariaLabel="Resize" {collapsed} />

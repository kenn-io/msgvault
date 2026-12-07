<script lang="ts">
  import { CopyCommand } from '@kenn-io/kit-ui';

  let { command }: { command: string } = $props();
</script>

<CopyCommand {command} width="fill" />

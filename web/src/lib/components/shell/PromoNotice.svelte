<script lang="ts">
  import { Notice } from '@kenn-io/kit-ui';
  import InfoIcon from '@lucide/svelte/icons/info';
  import { onMount } from 'svelte';
  import type { APIClient } from '../../api/client';
  import { reportPromo, reportWhenVisible } from '../../telemetry/actions';

  interface Props {
    client: APIClient;
  }
  let { client }: Props = $props();

  let notice = $state<{ text: string; url: string; address: string }>();

  async function claim() {
    try {
      // The daemon answers with the notice once per archive, then with nothing.
      const response = await client.fetch('/api/v1/promo/claim', { method: 'POST' });
      if (response.status !== 200) return;
      const { text, url } = (await response.json()) as { text: string; url: string };
      // The visible address leaves out the source tag.
      notice = { text, url, address: url.replace(/\?[^#]*/, '') };
      reportPromo(client, 'beta_notice_shown');
    } catch {
      // The notice is optional.
    }
  }

  // A background tab must not use up the notice before anyone sees it.
  onMount(() => reportWhenVisible(() => void claim()));
</script>

{#if notice}
  <Notice
    class="promo-notice"
    variant="inline"
    live={false}
    actionLabel="Dismiss"
    onaction={() => (notice = undefined)}
  >
    {#snippet icon()}<InfoIcon />{/snippet}
    {notice.text}
    <a
      href={notice.url}
      target="_blank"
      rel="noreferrer"
      onclick={() => reportPromo(client, 'beta_notice_clicked')}
      onauxclick={(event) => {
        // A middle click opens the link without a click event.
        if (event.button === 1) reportPromo(client, 'beta_notice_clicked');
      }}
    >
      {notice.address}
    </a>
  </Notice>
{/if}

<style>
  /* The strip spans its column, so its corners are square. */
  :global(.kit-notice.promo-notice) {
    flex-shrink: 0;
    border-radius: 0;
  }

  :global(.kit-notice.promo-notice a) {
    text-decoration: underline;
  }
</style>

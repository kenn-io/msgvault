<script lang="ts">
  import { rewriteMessagePath } from './lib/explore/state.svelte';
  import { getSettings as generatedGetSettings } from './lib/api/generated/api/api';
  import { Button, showFlash } from '@kenn-io/kit-ui';
  import { startTelemetryReporting, stopTelemetryReporting } from './lib/telemetry/actions';
  import { onDestroy, onMount } from 'svelte';
  import { receiveGoogleCallback } from './lib/settings/google-return';
  import { createSessionController, type SessionController } from './lib/api/session.svelte';
  import { provideKataReadiness } from './lib/kata/kata-ready.svelte';
  import { provideVisualReadiness } from './lib/search/visual-ready.svelte';
  import { provideMediaReadiness } from './lib/search/media-ready.svelte';
  import Login from './lib/components/auth/Login.svelte';
  import SettingsWorkspace from './lib/components/settings/SettingsWorkspace.svelte';
  import AppShell from './lib/components/shell/AppShell.svelte';
  import { startSessionReporting } from './lib/telemetry/session';
  import { mailFileImport } from './lib/sources/mail-file-import.svelte';
  import type { ExploreSearchMode } from './lib/explore/models';
  import { parseSearchMode, rememberSearchMode } from './lib/search/modes';
  import { startAppearance } from './lib/theme/preferences.svelte';
  let {
    session = createSessionController(),
  }: {
    session?: SessionController;
  } = $props();
  // The session, and so its client, lives as long as the page.
  // svelte-ignore state_referenced_locally
  provideKataReadiness(session.client);
  // svelte-ignore state_referenced_locally
  provideMediaReadiness(session.client);
  // svelte-ignore state_referenced_locally
  provideVisualReadiness(session.client);
  let oauthCallback = $state(false);
  rewriteMessagePath(window);
  let shellMounted = $derived(session.status !== undefined && session.authMode !== 'required');
  let searchModeDefault = $state<ExploreSearchMode | undefined>();
  let authenticated = false;
  let browserDefaultsRequestGeneration = 0;
  // Set when a search mode is saved while the browser-defaults load is in
  // flight. That load read the daemon before the save.
  let searchModeSavedSinceLoad = false;
  let sessions: ReturnType<typeof startSessionReporting> | undefined;
  onDestroy(startAppearance());
  onMount(() => {
    oauthCallback = receiveGoogleCallback();
    if (!oauthCallback) void session.bootstrap();
    return () => sessions?.stop();
  });
  $effect(() => {
    const isAuthenticated = session.authMode !== undefined && session.authMode !== 'required';
    if (!isAuthenticated) {
      if (authenticated) browserDefaultsRequestGeneration += 1;
      authenticated = false;
      return;
    }
    if (authenticated) return;
    authenticated = true;
    const generation = ++browserDefaultsRequestGeneration;
    searchModeSavedSinceLoad = false;
    void loadBrowserDefaults(generation);
  });
  // Register the telemetry transport before child screen effects create the shared reporter.
  $effect.pre(() => {
    if (session.authMode === undefined || session.authMode === 'required') return;
    const client = session.client;
    startTelemetryReporting(client, session.telemetryClient);
    sessions ??= startSessionReporting(client);
    sessions.signedIn(true);
    return () => {
      sessions?.signedIn(false);
      stopTelemetryReporting(client);
    };
  });
  async function loadBrowserDefaults(generation: number): Promise<void> {
    try {
      const { data } = await generatedGetSettings(session.client);
      if (generation !== browserDefaultsRequestGeneration || session.authMode === 'required') return;
      // A mode saved during this load is already this browser's remembered mode
      // for later tabs; applying the older daemon value here would re-resolve
      // the open view, which saving promises to leave alone.
      if (!searchModeSavedSinceLoad) {
        searchModeDefault = parseSearchMode(
          settingString(data?.settings.find(({ key }) => key === 'web.default_search_mode')),
        );
      }
    } catch {
      // Keep the safe fallback when settings authority is temporarily unavailable.
    }
  }
  function searchModeSaved(saved: string): void {
    searchModeSavedSinceLoad = true;
    const mode = parseSearchMode(saved);
    // The open view keeps its mode and URL; tabs opened later without a mode
    // in their link read this browser's remembered mode first.
    if (mode) rememberSearchMode(mode);
  }
  async function logout(): Promise<void> {
    if (session.loading) return;
    if (!await session.logout()) {
      showFlash('Log out failed', { tone: 'danger', durationMs: 8000 });
    }
  }
  function settingString(
    setting:
      | {
          value?: unknown;
        }
      | undefined,
  ): string | undefined {
    const value = setting?.value;
    return value && typeof value === 'object' && 'string' in value && typeof value.string === 'string'
      ? value.string
      : undefined;
  }
</script>

<!-- Leaving the page ends a running mail-file import, whichever screen is showing. -->
<svelte:window onbeforeunload={(event) => { if (mailFileImport.state === 'running') event.preventDefault(); }} />

<svelte:head>
  {#if !shellMounted}<title>msgvault</title>{/if}
</svelte:head>

{#if oauthCallback}
  <main class="boot-screen"><p class="boot-screen__brand">msgvault</p><p>Return to msgvault to finish. You can close this window.</p></main>
{:else if session.authMode === 'required'}
  <Login {session} />
{:else if shellMounted}
  <div inert={session.loading} style="display: contents">
  <AppShell client={session.client} {searchModeDefault} onLogout={session.authMode === 'session' ? logout : undefined}>
    {#snippet settings(cardDAVRequest, onCardDAVRequestConsumed, navigationTarget, category, onCategoryChange, onSources, onOpenStatus, onStatusChange, operationsController, onDirectoryChange, onOpenPerson)}
      <SettingsWorkspace
        client={session.client}
        plainHTTPWarning={session.status?.plain_http_warning ?? false}
        {cardDAVRequest}
        {onCardDAVRequestConsumed}
        {navigationTarget}
        {category}
        {onCategoryChange}
        {onSources}
        {onOpenStatus}
        {onStatusChange}
        {operationsController}
        {onDirectoryChange}
        {onOpenPerson}
        onSearchModeSaved={searchModeSaved}
      />
    {/snippet}
  </AppShell>
  </div>
{:else if session.error !== undefined}
  <main class="boot-screen" aria-label="Connection error">
    <p class="boot-screen__brand">msgvault</p>
    <h1>Can't reach the msgvault daemon</h1>
    <p role="alert">{session.error}</p>
    <Button tone="info" surface="solid" label="Retry" onclick={() => void session.bootstrap()} />
  </main>
{:else}
  <main class="boot-screen" aria-label="Connecting">
    <p class="boot-screen__brand">msgvault</p>
    <p>Connecting…</p>
  </main>
{/if}

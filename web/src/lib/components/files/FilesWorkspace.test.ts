import { MEDIA } from '@kenn-io/kit-ui';
import type { ComponentProps } from 'svelte';
import { startTelemetryReporting, stopTelemetryReporting } from '../../telemetry/actions';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { createCaptureClient } from '../../telemetry/capture.test-support';
import { VisualReadiness, visualReadinessKey } from '../../search/visual-ready.svelte';
import { IntegrationReadiness } from '../../kata/kata-ready.svelte';
import FilesWorkspace from './FilesWorkspace.svelte';
import FileViewer from './FileViewer.svelte';

vi.mock('./FileViewer.svelte', { spy: true });

const telemetryEvents: Array<{ event: string; properties: { search_type: string } }> = [];
beforeEach(() => { telemetryEvents.length = 0; });
const createAPIClient = (fetchFn: typeof fetch) => createCaptureClient(fetchFn, telemetryEvents);

function renderReady(props: ComponentProps<typeof FilesWorkspace>) {
  const readiness = new IntegrationReadiness(async () => true);
  const view = render(FilesWorkspace, { props, context: new Map([[visualReadinessKey, readiness]]) });
  return view;
}

it('asks for a word search when search by meaning is off, and shows its results', async () => {
  const modes: string[] = [];
  const client = createAPIClient(async input => {
    const body = await (input as Request).clone().json() as { predicate: { search_mode: string } };
    modes.push(body.predicate.search_mode);
    return body.predicate.search_mode === 'full_text'
      ? Response.json(response())
      : Response.json({ error: 'vector_not_enabled', message: 'Search is off' }, { status: 503 });
  });
  const predicate = { query: 'orchard', filters: [], presentation: 'table' as const };
  const sort = { field: 'occurred_at' as const, direction: 'desc' as const };
  const onSearchByMeaningOff = vi.fn(() => void view.rerender({ predicate: { ...predicate, search_mode: 'full_text' } }));
  const view = renderReady({ client, predicate: { ...predicate, search_mode: 'hybrid' }, sort, onSearchByMeaningOff });
  await screen.findByText('fixture.pdf');
  expect(modes).toEqual(['hybrid', 'full_text']);
  expect(onSearchByMeaningOff).toHaveBeenCalledOnce();
  expect(screen.queryByText('Search is off')).toBeNull();
});

it('offers setup with the visual search toggle hidden while visual search is not ready', async () => {
  const onConfigureVisualSearch = vi.fn();
  const readiness = new IntegrationReadiness(async () => undefined);
  render(FilesWorkspace, { props: {
    client: createAPIClient(async () => Response.json(response())),
    predicate: { filters: [], presentation: 'table' },
    sort: { field: 'occurred_at', direction: 'desc' },
    onConfigureVisualSearch
  }, context: new Map([[visualReadinessKey, readiness]]) });
  await screen.findByText('fixture.pdf');
  expect(screen.queryByRole('switch', { name: 'Visual search' })).toBeNull();
  await fireEvent.click(screen.getByRole('button', { name: 'Set up' }));
  expect(onConfigureVisualSearch).toHaveBeenCalledOnce();
  readiness.dispose();
});

function response() {
  return {
    files: [{
      id: 7, key: 'file:7', entry_key: 'message:11', message_id: 11, conversation_id: 21,
      occurred_at: '2026-07-18T12:00:00Z', source_id: 1, source_type: 'synthetic',
      source_identifier: 'archive@example.com', containing_title: 'Containing item',
      filename: 'fixture.pdf', mime_type: 'application/pdf', mime_family: 'pdf', size_bytes: 2048,
      participant_labels: ['Alice Example'], participant_domains: ['example.com'],
      content_state: 'unverified', content_available: null as boolean | null
    }],
    total_count: 1, cache_revision: 'cache-files', search_provenance: {}
  };
}

function personResponse() {
  const result = response();
  return {
    ...result,
    files: result.files.map((file) => ({
      ...file,
      person_provenance: {
        participant_ids: [42],
        roles: ['from', 'conversation_member'],
        directions: ['from_person', 'group']
      }
    }))
  };
}

function installResizeObservers() {
  const records: Array<{ observed: Element[]; disconnected: boolean }> = [];
  class ResizeObserverStub {
    private record = { observed: [] as Element[], disconnected: false };
    constructor(_callback: ResizeObserverCallback) { records.push(this.record); }
    observe(target: Element): void { this.record.observed.push(target); }
    unobserve(): void {}
    disconnect(): void { this.record.disconnected = true; }
  }
  vi.stubGlobal('ResizeObserver', ResizeObserverStub);
  return records;
}

describe('FilesWorkspace', () => {
  it.each([
    { label: 'sender', sender: 'Zoe Sender', expected: 'Zoe Sender' },
    { label: 'roster without a sender', sender: undefined, expected: 'Alice Recipient, Zoe Sender' }
  ])('shows the $label on a phone', async ({ sender, expected }) => {
    const originalMatchMedia = window.matchMedia;
    const media = vi.spyOn(window, 'matchMedia').mockImplementation(query => ({ ...originalMatchMedia(query), matches: query === MEDIA.compact }));
    try {
      const result = response();
      const client = createAPIClient(async () => Response.json({
        ...result,
        files: [{ ...result.files[0], participant_labels: ['Alice Recipient', 'Zoe Sender'], participant_domains: [], ...(sender ? { sender_label: sender } : {}) }]
      }));
      const rendered = renderReady({ client, predicate: { filters: [], presentation: 'table' }, sort: { field: 'occurred_at', direction: 'desc' } });
      await waitFor(() => expect(rendered.container.querySelector('.phone-sender')?.textContent).toBe(expected));
    } finally {
      media.mockRestore();
    }
  });

  it('reports each rejected image selection once as a search failure', async () => {
    const events = telemetryEvents;
    const client = createAPIClient(async () => Response.json(response()));
    renderReady({ client, predicate: { filters: [], presentation: 'table' }, sort: { field: 'occurred_at', direction: 'desc' } });
    await screen.findByText('fixture.pdf');
    await fireEvent.click(await screen.findByRole('switch', { name: 'Visual search' }));
    await waitFor(() => expect(screen.getByRole('grid', { name: 'Files results' }).getAttribute('aria-busy')).toBe('false'));
    const file = new File(['synthetic'], 'query.png', { type: 'image/png' });
    Object.defineProperty(file, 'size', { value: 21 * 1024 * 1024 });
    await fireEvent.change(screen.getByLabelText('Query image'), { target: { files: [file] } });
    await waitFor(() => expect(screen.getAllByText('Visual query images must be 20 MiB or smaller.').length).toBeGreaterThan(0));
    const failure = { event: 'error_shown', properties: { surface: 'web', kind: 'search' } };
    await waitFor(() => expect(events.filter(event => event.event === 'error_shown')).toEqual([failure]));
    await fireEvent.change(screen.getByLabelText('Query image'), { target: { files: [file] } });
    await waitFor(() => expect(events.filter(event => event.event === 'error_shown')).toEqual([failure, failure]));
  });
  it('shows ordinary matches and why while the built-in model gets ready, then retries on Enter', async () => {
    const notice = 'Downloading photo models (about 650 MB). Search again once ready.';
    const bodies: Array<{ visual_query?: string; cursor?: string }> = [];
    let ready = false;
    const client = createAPIClient(async (input) => {
      const request = input as Request;
      if (request.url.endsWith('/multimodal/status')) return Response.json({ local: true });
      const body = JSON.parse(await request.clone().text()) as { visual_query?: string; cursor?: string };
      bodies.push(body);
      if (body.visual_query) {
        if (!ready) return Response.json({ error: 'visual_search_not_ready', message: notice }, { status: 503 });
        const result = response();
        return Response.json({ ...result, files: [{ ...result.files[0], filename: 'beach.jpg' }] });
      }
      const result = response();
      if (body.cursor) return Response.json({ ...result, files: [{ ...result.files[0], id: 8, key: 'file:8', filename: 'second.pdf' }], total_count: 2 });
      return Response.json({ ...result, total_count: 2, next_cursor: 'page-2' });
    });
    const readiness = new VisualReadiness(client);
    render(FilesWorkspace, {
      props: { client, predicate: { filters: [], presentation: 'table' }, sort: { field: 'occurred_at', direction: 'desc' } },
      context: new Map([[visualReadinessKey, readiness]])
    });
    await fireEvent.click(await screen.findByRole('switch', { name: 'Visual search' }));
    expect(screen.queryByLabelText('Query image')).toBeNull();
    expect(screen.queryByText('Visual query')).toBeNull();
    const download = 'Downloads any missing photo models (about 650 MB).';
    expect(screen.getByText(download)).toBeDefined();
    expect(screen.queryByText('The query is sent to the configured visual embedding provider.')).toBeNull();

    const query = screen.getByRole('searchbox', { name: 'Search attachment pixels' });
    await fireEvent.input(query, { target: { value: 'dog on the beach' } });
    await fireEvent.keyDown(query, { key: 'Enter' });
    await screen.findByText(`${notice} Showing files that match your other filters.`);
    expect(screen.queryByText(download)).toBeNull();
    await screen.findByText('fixture.pdf');

    const grid = screen.getByRole('grid', { name: 'Files results' });
    await fireEvent.keyDown(grid, { key: 'PageDown' });
    await screen.findByText('second.pdf');
    expect(bodies.at(-1)?.cursor).toBe('page-2');
    expect(bodies.at(-1)?.visual_query).toBeUndefined();

    ready = true;
    await fireEvent.keyDown(query, { key: 'Enter' });
    await screen.findByText('beach.jpg');
    expect(screen.queryByText(`${notice} Showing files that match your other filters.`)).toBeNull();
    readiness.dispose();
  });

  async function visualSearchBox() {
    const bodies: string[] = [];
    const client = createAPIClient(async (input) => {
      bodies.push(await (input as Request).clone().text());
      return Response.json(response());
    });
    renderReady({ client, predicate: { filters: [], presentation: 'table' }, sort: { field: 'occurred_at', direction: 'desc' } });
    await fireEvent.click(await screen.findByRole('switch', { name: 'Visual search' }));
    const query = screen.getByRole('searchbox', { name: 'Search attachment pixels' }) as HTMLInputElement;
    const sent = () => bodies.flatMap((body) => /"visual_query":"([^"]*)"/.exec(body)?.[1] ?? []);
    return { bodies, query, sent };
  }
  it('sends a visual query on Enter only once the input method has accepted the word', async () => {
    const { query, sent } = await visualSearchBox();
    await fireEvent.input(query, { target: { value: 'あお' } });
    await fireEvent.keyDown(query, { key: 'Enter', isComposing: true });
    await fireEvent.keyDown(query, { key: 'Enter', keyCode: 229 });
    await fireEvent.input(query, { target: { value: '青空' } });
    await fireEvent.keyDown(query, { key: 'Enter' });
    await waitFor(() => expect(sent()).toContain('青空'));
    expect(sent()).not.toContain('あお');
  });
  it('waits for the input method to accept a word before searching after a pause', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const { query, sent } = await visualSearchBox();
      await fireEvent.compositionStart(query);
      await fireEvent.input(query, { target: { value: 'あお' }, isComposing: true });
      await vi.advanceTimersByTimeAsync(1_000);
      expect(sent()).toEqual([]);
      await fireEvent.input(query, { target: { value: '青空' }, isComposing: true });
      await fireEvent.compositionEnd(query);
      await vi.advanceTimersByTimeAsync(1_000);
      await waitFor(() => expect(sent()).toEqual(['青空']));
      // A box rebuilt mid-word never ends its composition; later typing still searches.
      await fireEvent.compositionStart(query);
      await fireEvent.input(query, { target: { value: 'う' }, isComposing: true });
      await fireEvent.input(query, { target: { value: 'harbor' } });
      await vi.advanceTimersByTimeAsync(1_000);
      await waitFor(() => expect(sent()).toEqual(['青空', 'harbor']));
    } finally {
      vi.useRealTimers();
    }
  });
  it('keeps the query image and sends nothing while a word is being composed', async () => {
    const { bodies, query } = await visualSearchBox();
    await fireEvent.change(screen.getByLabelText('Query image'), { target: { files: [new File(['synthetic'], 'query.png', { type: 'image/png' })] } });
    await screen.findByRole('button', { name: 'Remove query image' });
    await waitFor(() => expect(bodies.at(-1)).toContain('c3ludGhldGlj'));
    const requests = bodies.length;
    await fireEvent.compositionStart(query);
    await fireEvent.input(query, { target: { value: 'あお' }, isComposing: true });
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(screen.queryByRole('button', { name: 'Remove query image' })).not.toBeNull();
    expect(bodies).toHaveLength(requests);
    await fireEvent.compositionEnd(query);
    expect(screen.queryByRole('button', { name: 'Remove query image' })).toBeNull();
  });
  it('cancels a pending search as soon as a composition starts', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const { query, sent } = await visualSearchBox();
      await fireEvent.input(query, { target: { value: 'harbor' } });
      await fireEvent.compositionStart(query);
      await vi.advanceTimersByTimeAsync(1_000);
      expect(sent()).toEqual([]);
    } finally {
      vi.useRealTimers();
    }
  });
  it('searches the accepted text when the input method ends without an input event', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const { query, sent } = await visualSearchBox();
      await fireEvent.compositionStart(query);
      await fireEvent.input(query, { target: { value: 'あお' }, isComposing: true });
      query.value = '青空';
      await fireEvent.compositionEnd(query);
      await vi.advanceTimersByTimeAsync(1_000);
      await waitFor(() => expect(sent()).toEqual(['青空']));
    } finally {
      vi.useRealTimers();
    }
  });
  it.each(['submitted', 'image', 'visual', 'nonempty'])('counts only submitted empty %s searches', async (kind) => {
    const events = telemetryEvents;
    const fetchFn = vi.fn<typeof fetch>(async () => {
      return Response.json(kind === 'nonempty' ? response() : { ...response(), files: [], total_count: 0 });
    });
    const client = createAPIClient(fetchFn);
    const rendered = renderReady({
      client,
      predicate: { query: kind === 'image' || kind === 'visual' ? '' : 'missing', search_mode: 'full_text', filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' },
      submitted: kind === 'submitted' || kind === 'nonempty',
    });
    await waitFor(() => expect(screen.getByRole('grid', { name: 'Files results' }).getAttribute('aria-busy')).toBe('false'));
    if (kind === 'visual') {
      await fireEvent.click(await screen.findByRole('switch', { name: 'Visual search' }));
      const query = screen.getByRole('searchbox', { name: 'Search attachment pixels' });
      await fireEvent.input(query, { target: { value: 'blue sky' } });
      await waitFor(() => expect(events.some((event) => event.event === 'search_run')).toBe(true));
      expect(events.some((event) => event.event === 'search_empty')).toBe(false);
      await fireEvent.keyDown(query, { key: 'Enter' });
    }
    if (kind === 'image') {
      await fireEvent.click(await screen.findByRole('switch', { name: 'Visual search' }));
      await fireEvent.change(screen.getByLabelText('Query image'), { target: { files: [new File(['synthetic'], 'query.png', { type: 'image/png' })] } });
      await waitFor(() => expect(events.some((event) => event.event === 'search_empty')).toBe(true));
    }
    await waitFor(() => expect(events.some((event) => event.event === 'search_run')).toBe(true));
    await waitFor(() => expect(events.filter((event) => event.event === 'search_empty')).toHaveLength(kind === 'nonempty' ? 0 : 1));
    if (kind === 'submitted') {
      // Today's search keys are already claimed, so the reporter's calls show what the unsubmitted search reported.
      const daily = vi.spyOn(startTelemetryReporting(client), 'reportDaily');
      await rendered.rerender({ submitted: false, sort: { field: 'occurred_at', direction: 'asc' }, filenameQuery: 'typed' });
      await waitFor(() => expect(screen.getByRole('grid', { name: 'Files results' }).getAttribute('aria-busy')).toBe('false'));
      await waitFor(() => expect(daily.mock.calls.map(([key]) => key)).toContain('search_run:text'));
      expect(daily.mock.calls.map(([key]) => key)).not.toContain('search_empty:text');
    }
  });

  it.each(['text', 'visual', 'image', 'combined'])('reports accepted %s searches', async (kind) => {
    const events = telemetryEvents;
    let textSearchRequests = 0, resolveStale!: (response: Response) => void;
    const fetchFn = vi.fn<typeof fetch>(async (input): Promise<Response> => {
      return kind === 'text' && ++textSearchRequests === 2 ? new Promise<Response>((resolve) => { resolveStale = resolve; }) : Response.json(response());
    });
    const client = createAPIClient(fetchFn);
    const daily = vi.spyOn(startTelemetryReporting(client), 'reportDaily');
    const rendered = renderReady({
      client, predicate: { query: kind === 'text' || kind === 'combined' ? 'needle' : '', search_mode: 'full_text', filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' },
    });
    await screen.findByText('fixture.pdf');
    await waitFor(() => expect(events.map((e) => e.properties.search_type)).toEqual(kind === 'text' || kind === 'combined' ? ['text'] : []));
    if (kind === 'text') {
      const search = (query: string, search_mode: 'full_text' | 'semantic' = 'full_text') => rendered.rerender({ predicate: { query, search_mode, filters: [], presentation: 'table' } });
      await search('superseded', 'semantic');
      await waitFor(() => expect(resolveStale).toBeDefined());
      await search('current');
      await waitFor(() => expect(textSearchRequests).toBe(3));
      resolveStale(Response.json(response()));
      await new Promise((resolve) => setTimeout(resolve, 0));
      expect(daily.mock.calls.map(([key]) => key)).toEqual(['search_run:text', 'search_run:text']);
      await rendered.rerender({ sort: { field: 'occurred_at', direction: 'asc' } });
      await waitFor(() => expect(daily.mock.calls.map(([key]) => key)).toEqual(['search_run:text', 'search_run:text', 'search_run:text']));
      stopTelemetryReporting(client);
      return;
    }
    await fireEvent.click(await screen.findByRole('switch', { name: 'Visual search' }));
    await waitFor(() => expect(screen.getByRole('grid', { name: 'Files results' }).getAttribute('aria-busy')).toBe('false'));
    if (kind === 'combined') await waitFor(() => expect(daily.mock.calls.map(([key]) => key)).toEqual(['search_run:text', 'search_run:text']));
    events.length = 0;
    if (kind === 'image') {
      await fireEvent.change(screen.getByLabelText('Query image'), { target: { files: [new File(['synthetic'], 'query.png', { type: 'image/png' })] } });
    } else {
      await fireEvent.input(screen.getByRole('searchbox', { name: 'Search attachment pixels' }), { target: { value: 'blue sky' } });
    }
    await waitFor(() => expect(events.at(-1)?.properties.search_type).toBe('semantic'), { timeout: 5000 });
    expect(events.map((e) => e.properties.search_type)).toEqual(['semantic']);
    stopTelemetryReporting(client);
  });

  it.each([
    {
      state: 'loading',
      fetchFn: vi.fn<typeof fetch>(() => new Promise<Response>(() => {})),
      expected: null,
      rendered: 'Loading files…'
    },
    {
      state: 'empty',
      fetchFn: vi.fn<typeof fetch>(async () => Response.json({
        files: [], total_count: 0, cache_revision: 'empty', search_provenance: {}
      })),
      expected: '2',
      rendered: 'No files match this view.'
    },
    {
      state: 'error',
      fetchFn: vi.fn<typeof fetch>(async () => Response.json(
        { error: 'internal_error', message: 'Synthetic file failure.' }, { status: 500 }
      )),
      expected: null,
      rendered: "Can't load files"
    },
    {
      state: 'degraded',
      fetchFn: vi.fn<typeof fetch>(async () => Response.json({
        error: 'analytical_cache_unavailable', message: 'Synthetic cache unavailable.',
        readiness: 'absent', recovery_action: 'msgvault build-cache'
      }, { status: 503 })),
      expected: null,
      rendered: 'Synthetic cache unavailable.'
    }
  ])('reports an honest row count for the $state state', async ({ fetchFn, expected, rendered }) => {
    render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }
    });

    const grid = await screen.findByRole('grid', { name: 'Files results' });
    await screen.findByText(rendered);
    expect(grid.getAttribute('aria-rowcount')).toBe(expected);
    expect(screen.queryByText('0 files') !== null).toBe(expected !== null);
  });

  it('reports a displayed file query failure and reloads after retry', async () => {
    let failed = true;
    const fetchFn: typeof fetch = async () => failed
      ? Response.json({
        error: 'query_resource_exhausted',
        message: 'This query needs more memory or temporary disk space.',
      }, { status: 503 })
      : Response.json(response());
    render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }
    });

    expect(await screen.findByText('This query needs more memory or temporary disk space.')).toBeDefined();
    expect(screen.getByText('Error code: 503')).toBeDefined();
    await waitFor(() => expect(telemetryEvents).toEqual([{ event: 'error_shown', properties: { surface: 'web', kind: 'other' } }]));
    failed = false;
    await fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByText('fixture.pdf')).not.toBeNull();
    expect(screen.queryByText('Error code: 503')).toBeNull();
  });

  it.each([
    ['a server error', async () => Response.json({ error: 'internal_error', message: 'Synthetic file failure.' }, { status: 500 }), 'Error code: 500'],
    ['a rejected fetch', async () => { throw new TypeError('network unreachable'); }, "Couldn't reach the server. Error code: network"]
  ])('shows a failed list after %s and reloads it', async (_name, respond, description) => {
    let failed = true;
    const fetchFn: typeof fetch = async () => failed ? respond() : Response.json(response());
    render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }
    });

    expect(await screen.findByText(description)).toBeDefined();
    expect(screen.getByText("Can't load files")).toBeDefined();
    expect(screen.getByRole('button', { name: /Copy details/ })).toBeDefined();
    failed = false;
    await fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(await screen.findByText('fixture.pdf')).not.toBeNull();
  });

  it('shows mailbox and source type labels in file rows', async () => {
    const result = response();
    const first = result.files[0]!;
    first.source_type = 'imap';
    first.source_identifier = 'imaps://work@example.com@imap.example.com:993';
    result.files.push({ ...first, id: 8, key: 'file:8', source_type: 'slack', source_identifier: 'https://chat.example.com/archive' });
    result.total_count = 2;
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json(result));
    render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }
    });

    const grid = await screen.findByRole('grid', { name: 'Files results' });
    expect(await within(grid).findByRole('gridcell', { name: 'work@example.com' })).toBeDefined();
    expect(await within(grid).findByRole('gridcell', { name: 'Slack' })).toBeDefined();
  });

  it.each([
    { scope: undefined, peopleColumn: '5', label: 'all files' },
    { scope: { kind: 'person' as const, id: 1 }, peopleColumn: '6', label: 'person files' }
  ])('keeps cell column positions for $label', async ({ scope, peopleColumn }) => {
    render(FilesWorkspace, {
      client: createAPIClient(async () => Response.json(response())), predicate: { filters: [], presentation: 'table' },
      identityScope: scope, sort: { field: 'occurred_at', direction: 'desc' }
    });
    const row = await screen.findByRole('row', { name: /fixture.pdf/ });
    expect(within(row).getByRole('gridcell', { name: '2 KB' }).getAttribute('aria-colindex')).toBe('4');
    expect(row.querySelector('.cell--people')?.getAttribute('aria-colindex')).toBe(peopleColumn);
  });

  it('keeps headers and virtual rows in one focusable grid', async () => {
    render(FilesWorkspace, {
      client: createAPIClient(async () => Response.json(response())), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }
    });

    const grid = await screen.findByRole('grid', { name: 'Files results' });
    expect(screen.getAllByRole('grid')).toHaveLength(1);
    expect(grid.contains(screen.getByRole('columnheader', { name: 'Filename' }))).toBe(true);
    const rows = await screen.findAllByRole('row', { name: /fixture.pdf/ });
    expect(rows).toHaveLength(1);
    expect(grid.contains(rows[0])).toBe(true);
  });

  it('retries a building analytical cache and renders files when it becomes ready', async () => {
    vi.useFakeTimers();
    let calls = 0;
    const fetchFn = vi.fn<typeof fetch>(async () => {
      calls += 1;
      if (calls === 1) return Response.json({
        error: 'analytical_cache_unavailable', message: 'The analytical cache is being prepared',
        readiness: 'building', recovery_action: ''
      }, { status: 503 });
      return Response.json(response());
    });
    const rendered = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }
    });

    expect(await screen.findByText('Preparing analytical cache…')).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    await vi.advanceTimersByTimeAsync(1_000);
    expect(await screen.findByText('fixture.pdf')).toBeDefined();
    expect(calls).toBe(2);

    rendered.unmount();
    vi.useRealTimers();
  });

  it('preserves a later-page file restoration across initial cache preparation', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const first = response();
    first.files[0] = { ...first.files[0]!, id: 1, key: 'file:1', filename: 'first.pdf' };
    Object.assign(first, { total_count: 2, next_cursor: 'page-2' });
    const second = response();
    second.files[0] = { ...second.files[0]!, id: 900, key: 'file:900', filename: 'deep.pdf' };
    second.total_count = 2;
    let initialCalls = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url, document.baseURI).pathname;
      if (path === '/api/v1/files/900') return Response.json({
        id: 900, message_id: 11, conversation_id: 21, filename: 'deep.pdf', mime_type: 'application/pdf',
        size_bytes: 2048, content_state: 'missing_blob', content_available: false
      });
      const body = await request.clone().json() as { cursor?: string };
      if (body.cursor === 'page-2') return Response.json(second);
      initialCalls += 1;
      if (initialCalls === 1) return Response.json({
        error: 'analytical_cache_unavailable', message: 'The analytical cache is being prepared',
        readiness: 'building', recovery_action: ''
      }, { status: 503 });
      return Response.json(first);
    });
    const onRestorationComplete = vi.fn();
    const rendered = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }, selectedKey: 'file:900',
      activeKey: 'file:900', restorationEpoch: 11, onRestorationComplete
    });
    try {
      expect(await screen.findByText('Preparing analytical cache…')).toBeDefined();
      expect(onRestorationComplete).not.toHaveBeenCalled();

      await vi.advanceTimersByTimeAsync(1_000);
      await waitFor(() => expect(onRestorationComplete).toHaveBeenCalledWith(11));
      expect(await screen.findByRole('dialog', { name: 'View deep.pdf' })).toBeDefined();
      expect(initialCalls).toBe(2);
    } finally {
      rendered.unmount();
      vi.useRealTimers();
    }
  });

  it('cancels cache-readiness polling when the Files workspace is destroyed', async () => {
    vi.useFakeTimers();
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
      error: 'analytical_cache_unavailable', message: 'The analytical cache is being prepared',
      readiness: 'building', recovery_action: ''
    }, { status: 503 }));
    const rendered = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }
    });
    await Promise.resolve();
    await Promise.resolve();
    expect(fetchFn).toHaveBeenCalledOnce();

    rendered.unmount();
    await vi.advanceTimersByTimeAsync(1_000);
    expect(fetchFn).toHaveBeenCalledOnce();
  });

  it('replaces a list served by a provisional startup cache once the refresh ends', async () => {
    vi.useFakeTimers();
    const pending = { headers: { 'X-Msgvault-Analytics-Refresh': 'pending' } };
    const archive = { settled: false, filename: 'old.pdf', health: 0 };
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const init = archive.settled ? undefined : pending;
      if (new URL(request.url, document.baseURI).pathname === '/health') {
        archive.health += 1;
        return Response.json({ status: 'ok', analytics_engine: 'duckdb' }, init);
      }
      const page = response();
      page.files[0] = { ...page.files[0]!, filename: archive.filename };
      return Response.json(page, init);
    });
    const rendered = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }
    });
    try {
      await vi.waitFor(() => expect(screen.getByText('old.pdf')).toBeDefined());
      await vi.advanceTimersByTimeAsync(3_000);
      expect(screen.getByText('old.pdf')).toBeDefined();

      archive.settled = true;
      archive.filename = 'new.pdf';
      await vi.advanceTimersByTimeAsync(3_000);
      await vi.waitFor(() => expect(screen.getByText('new.pdf')).toBeDefined());
      expect(screen.queryByText('old.pdf')).toBeNull();

      const checks = archive.health;
      await vi.advanceTimersByTimeAsync(10_000);
      expect(archive.health).toBe(checks);
    } finally {
      rendered.unmount();
    }
  });

  it('replaces a list at once when the serving engine changed before the first status check', async () => {
    vi.useFakeTimers();
    let lists = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const pending = { 'X-Msgvault-Analytics-Refresh': 'pending' };
      if (new URL(request.url, document.baseURI).pathname === '/health') {
        return Response.json({ status: 'ok', analytics_engine: 'duckdb' }, { headers: pending });
      }
      lists += 1;
      const page = response();
      page.files[0] = { ...page.files[0]!, filename: lists === 1 ? 'old.pdf' : 'new.pdf' };
      return Response.json(page, { headers: { ...pending, 'X-Msgvault-Analytics-Engine': lists === 1 ? 'sql-fallback' : 'duckdb' } });
    });
    const rendered = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }
    });
    try {
      await vi.advanceTimersByTimeAsync(1_000);
      await vi.waitFor(() => expect(screen.getByText('new.pdf')).toBeDefined());
    } finally {
      rendered.unmount();
    }
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it('requests a bounded canonical page and commits stable sortable headers', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      return Response.json(response());
    });
    const onSortChange = vi.fn();
    render(FilesWorkspace, {
      client: createAPIClient(fetchFn),
      predicate: {
        query: 'quarterly', search_mode: 'full_text',
        filters: [{ dimension: 'participant', values: ['42'] }], presentation: 'table'
      },
      sort: { field: 'occurred_at', direction: 'desc' },
      filenameQuery: 'invoice',
      mimeFamilies: ['pdf'],
      onSortChange
    });

    expect(await screen.findByText('fixture.pdf')).toBeDefined();
    await expect(requests[0]!.clone().json()).resolves.toMatchObject({
      predicate: { query: 'quarterly', search_mode: 'full_text', filters: [{ dimension: 'participant', values: ['42'] }] },
      sort: { field: 'occurred_at', direction: 'desc' }, limit: 500,
      filename_query: 'invoice', mime_families: ['pdf']
    });
    await fireEvent.click(screen.getByRole('button', { name: 'Sort by date' }));
    expect(onSortChange).toHaveBeenCalledWith({ field: 'occurred_at', direction: 'asc' });
    await fireEvent.click(screen.getByRole('button', { name: 'Sort by filename' }));
    expect(onSortChange).toHaveBeenCalledWith({ field: 'filename', direction: 'asc' });
    await fireEvent.click(screen.getByRole('button', { name: 'Sort by size' }));
    expect(onSortChange).toHaveBeenCalledWith({ field: 'size', direction: 'asc' });
  });

  it('defaults a person Files view to incoming non-visual files and renders exact provenance', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      return Response.json(personResponse());
    });
    render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      identityScope: { kind: 'person', id: 1 },
      sort: { field: 'occurred_at', direction: 'desc' }
    });

    expect(await screen.findByText('fixture.pdf')).toBeDefined();
    expect(new URL(requests[0]!.url).pathname).toBe('/api/v1/participants/1/files/search');
    await expect(requests[0]!.clone().json()).resolves.toMatchObject({
      directions: ['from_person'],
      mime_families: ['pdf', 'audio', 'text', 'document', 'archive', 'other']
    });
    expect(screen.getByRole('radio', { name: 'Files' }).getAttribute('aria-checked')).toBe('true');
    expect(screen.getByText('From them · Group conversation')).toBeDefined();
  });

  it('keeps durable-person file searches separate from analytical participant searches', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      return Response.json(personResponse());
    });
    render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      // The production union gains this explicit durable-person scope. The
      // cast lets this regression prove the current fallback is unsafe.
      identityScope: { kind: 'durable-person', id: 7 } as never,
      sort: { field: 'occurred_at', direction: 'desc' }
    });

    await screen.findByText('fixture.pdf');
    expect(new URL(requests[0]!.url).pathname).toBe('/api/v1/people/7/files/search');
    expect(requests.some((request) => new URL(request.url).pathname === '/api/v1/participants/7/files/search')).toBe(false);
    expect(requests.some((request) => new URL(request.url).pathname === '/api/v1/files/search')).toBe(false);
  });

  it('updates the person direction union without exposing controls outside person scope', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      return Response.json(personResponse());
    });
    const view = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      identityScope: { kind: 'person', id: 1 },
      sort: { field: 'occurred_at', direction: 'desc' }
    });
    await screen.findByText('fixture.pdf');

    const from = screen.getByRole<HTMLInputElement>('checkbox', { name: 'From them' });
    const to = screen.getByRole<HTMLInputElement>('checkbox', { name: 'To them' });
    expect(from.disabled).toBe(true);
    expect(to.disabled).toBe(false);

    await fireEvent.click(to);
    await waitFor(() => expect(requests).toHaveLength(2));
    await expect(requests[1]!.clone().json()).resolves.toMatchObject({
      directions: ['from_person', 'to_person']
    });
    expect(from.disabled).toBe(false);
    expect(to.disabled).toBe(false);

    await fireEvent.click(from);
    await waitFor(() => expect(requests).toHaveLength(3));
    await expect(requests[2]!.clone().json()).resolves.toMatchObject({
      directions: ['to_person']
    });
    expect(from.checked).toBe(false);
    expect(to.checked).toBe(true);
    expect(to.disabled).toBe(true);

    await fireEvent.click(from);
    await waitFor(() => expect(requests).toHaveLength(4));
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Group conversations' }));
    await waitFor(() => expect(requests).toHaveLength(5));
    await expect(requests[4]!.clone().json()).resolves.toMatchObject({
      directions: ['from_person', 'to_person', 'group']
    });

    await view.rerender({ identityScope: { kind: 'domain', domain: 'example.com' } });
    await waitFor(() => expect(screen.queryByRole('checkbox', { name: 'To them' })).toBeNull());
    expect(screen.queryByRole('radio', { name: 'Files' })).toBeNull();
  });

  it('switches a person to bounded image/video media cards and reuses the file viewer', async () => {
    const searchRequests: Request[] = [];
    const mediaResult = personResponse();
    mediaResult.files[0] = {
      ...mediaResult.files[0]!, id: 8, key: 'file:8', filename: 'photo.png',
      mime_type: 'image/png', mime_family: 'image', content_state: 'metadata_only',
      content_available: false
    };
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path === '/api/v1/files/8') return Response.json({
        id: 8, message_id: 11, conversation_id: 21, entry_key: 'message:11',
        filename: 'photo.png', mime_type: 'image/png', size_bytes: 8,
        content_state: 'metadata_only', content_available: false
      });
      searchRequests.push(request);
      const body = await request.clone().json() as { mime_families?: string[] };
      return Response.json(body.mime_families?.includes('image') ? mediaResult : personResponse());
    });
    render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      identityScope: { kind: 'person', id: 1 },
      sort: { field: 'occurred_at', direction: 'desc' }
    });
    await screen.findByText('fixture.pdf');

    await fireEvent.click(screen.getByRole('radio', { name: 'Media' }));
    expect(await screen.findByRole('button', { name: 'Open photo.png' })).toBeDefined();
    await expect(searchRequests[1]!.clone().json()).resolves.toMatchObject({
      directions: ['from_person'], mime_families: ['image', 'video']
    });
    expect(screen.getByText('archive@example.com')).toBeDefined();
    expect(screen.getByText('From them · Group conversation')).toBeDefined();

    await fireEvent.click(screen.getByRole('button', { name: 'Open photo.png' }));
    expect(await screen.findByRole('dialog', { name: 'View photo.png' })).toBeDefined();
    expect(screen.getByRole('button', { name: 'Open message' })).toBeDefined();
  });

  it('observes the grid and header when a Media view becomes Files', async () => {
    const records = installResizeObservers();
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json(personResponse()));
    const view = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      identityScope: { kind: 'person', id: 1 }, personPresentation: 'media',
      sort: { field: 'occurred_at', direction: 'desc' }
    });

    await screen.findByText('fixture.pdf');
    expect(records.some((record) => record.observed.some((el) => el.matches('[role="grid"], .table-header')))).toBe(false);

    await view.rerender({ personPresentation: 'files' });

    const grid = await screen.findByRole('grid', { name: 'Files results' });
    const header = grid.querySelector('.table-header');
    expect(header).not.toBeNull();
    const gridObservers = records.filter((record) => record.observed[0] === grid && record.observed[1] === header && record.observed.length === 2);
    expect(gridObservers).toHaveLength(1);
    expect(gridObservers[0]!.disconnected).toBe(false);
  });

  it('disconnects the old observer and observes replacement elements across a Files transition', async () => {
    const records = installResizeObservers();
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json(personResponse()));
    const view = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      identityScope: { kind: 'person', id: 1 }, personPresentation: 'files',
      sort: { field: 'occurred_at', direction: 'desc' }
    });

    const initialGrid = await screen.findByRole('grid', { name: 'Files results' });
    const initialHeader = initialGrid.querySelector('.table-header');
    expect(initialHeader).not.toBeNull();
    const initialObservers = records.filter((record) => record.observed.includes(initialGrid));
    expect(initialObservers.some((record) => record.observed.length === 2 && record.observed[0] === initialGrid && record.observed[1] === initialHeader)).toBe(true);

    await view.rerender({ personPresentation: 'media' });
    await screen.findByRole('radio', { name: 'Media' });
    expect(screen.queryByRole('grid', { name: 'Files results' })).toBeNull();
    for (const observer of initialObservers) expect(observer.disconnected).toBe(true);

    await view.rerender({ personPresentation: 'files' });

    const replacementGrid = await screen.findByRole('grid', { name: 'Files results' });
    const replacementHeader = replacementGrid.querySelector('.table-header');
    expect(replacementHeader).not.toBeNull();
    expect(replacementGrid).not.toBe(initialGrid);
    expect(replacementHeader).not.toBe(initialHeader);
    const replacementObservers = records.filter((record) => !record.disconnected && record.observed.length === 2 && record.observed[0] === replacementGrid && record.observed[1] === replacementHeader);
    expect(replacementObservers).toHaveLength(1);
  });

  it('restarts a media gallery after a terminal cursor failure', async () => {
    const first = personResponse();
    first.files[0] = {
      ...first.files[0]!, filename: 'first.png', mime_type: 'image/png', mime_family: 'image',
      content_state: 'metadata_only', content_available: false
    };
    Object.assign(first, { total_count: 2, next_cursor: 'dead-page' });
    const reloaded = personResponse();
    reloaded.files = [
      first.files[0]!,
      { ...first.files[0]!, id: 8, key: 'file:8', filename: 'recovered.png' }
    ];
    reloaded.total_count = 2;
    let initialCalls = 0;
    let cursorCalls = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const body = await request.clone().json() as { cursor?: string };
      if (body.cursor) {
        cursorCalls += 1;
        return Response.json(
          { error: 'archive_revision_changed', message: 'Results changed under this cursor.' },
          { status: 409 }
        );
      }
      initialCalls += 1;
      return Response.json(initialCalls === 1 ? first : reloaded);
    });
    render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      identityScope: { kind: 'person', id: 1 }, personPresentation: 'media',
      sort: { field: 'occurred_at', direction: 'desc' }
    });

    expect(await screen.findByRole('button', { name: 'Open first.png' })).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Load more media' }));
    expect((await screen.findByRole('alert')).textContent).toContain('Results changed under this cursor.');
    expect(screen.queryByRole('button', { name: 'Load more media' })).toBeNull();

    await fireEvent.click(screen.getByRole('button', { name: 'Reload media' }));
    expect(await screen.findByRole('button', { name: 'Open recovered.png' })).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(initialCalls).toBe(2);
    expect(cursorCalls).toBe(1);
  });

  it('does not open the active file when Enter activates a focused sort control', async () => {
    const onSortChange = vi.fn();
    const onSelectedKey = vi.fn();
    render(FilesWorkspace, {
      client: createAPIClient(vi.fn<typeof fetch>(async () => Response.json(response()))),
      predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' },
      onSortChange,
      onSelectedKey
    });

    await screen.findByText('fixture.pdf');
    const sort = screen.getByRole('button', { name: 'Sort by date' });
    sort.focus();
    await fireEvent.keyDown(sort, { key: 'Enter' });

    expect(onSelectedKey).not.toHaveBeenCalled();
    expect(screen.queryByRole('dialog')).toBeNull();
    await fireEvent.click(sort);
    expect(onSortChange).toHaveBeenCalledOnce();
  });

  it('loads bounded cursor pages until a durable selected file is restored', async () => {
    document.documentElement.style.removeProperty('--table-short-row-height');
    const frames = new Map<number, FrameRequestCallback>();
    let nextFrame = 1;
    vi.stubGlobal('requestAnimationFrame', vi.fn((callback: FrameRequestCallback) => {
      const frame = nextFrame++;
      frames.set(frame, callback);
      return frame;
    }));
    vi.stubGlobal('cancelAnimationFrame', vi.fn((frame: number) => frames.delete(frame)));
    const requests: Request[] = [];
    const first = response();
    first.files[0]!.key = 'file:1';
    first.files[0]!.id = 1;
    first.files[0]!.filename = 'first.pdf';
    first.total_count = 50_000;
    Object.assign(first, { next_cursor: 'page-2' });
    const second = response();
    second.files[0]!.key = 'file:900';
    second.files[0]!.id = 900;
    second.files[0]!.filename = 'deep.pdf';
    second.total_count = 50_000;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      const path = new URL(request.url, document.baseURI).pathname;
      if (path === '/api/v1/files/900') return Response.json({
        id: 900, message_id: 11, conversation_id: 21, filename: 'deep.pdf', mime_type: 'application/pdf',
        size_bytes: 2048, content_state: 'missing_blob', content_available: false
      });
      const body = await request.clone().json() as { cursor?: string };
      return Response.json(body.cursor ? second : first);
    });
    const onRestorationComplete = vi.fn();

    const { container } = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }, selectedKey: 'file:900',
      activeKey: 'file:900', restorationEpoch: 7, onRestorationComplete
    });

    expect(await screen.findByRole('dialog', { name: 'View deep.pdf' })).toBeDefined();
    expect(requests.filter((request) => new URL(request.url).pathname === '/api/v1/files/search')).toHaveLength(2);
    const grid = screen.getByRole('grid', { name: 'Files results' });
    expect(await screen.findByText('Preparing files layout…')).toBeDefined();
    expect(onRestorationComplete).not.toHaveBeenCalled();
    expect(grid.getAttribute('aria-activedescendant')).toBeNull();

    document.documentElement.style.setProperty('--table-short-row-height', '36px');
    const [frame, callback] = [...frames.entries()][0]!;
    frames.delete(frame);
    callback(performance.now());

    await waitFor(() => expect(onRestorationComplete).toHaveBeenCalledWith(7));
    expect(grid.getAttribute('aria-activedescendant')).toBe('file-row-900');
    expect(container.querySelector('#file-row-900')).not.toBeNull();
    expect(screen.getAllByRole('row')).toHaveLength(3);
  });

  it('pages with PageDown past the loaded rows and back with PageUp', async () => {
    const first = response();
    Object.assign(first, { total_count: 2, next_cursor: 'page-2' });
    const second = response();
    second.files[0] = { ...second.files[0]!, id: 8, key: 'file:8', filename: 'later.pdf' };
    second.total_count = 2;
    const cursors: Array<string | undefined> = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const body = await request.clone().json() as { cursor?: string };
      cursors.push(body.cursor);
      return Response.json(body.cursor === 'page-2' ? second : first);
    });
    const onActiveKey = vi.fn();
    render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }, onActiveKey
    });

    const grid = await screen.findByRole('grid', { name: 'Files results' });
    await screen.findByRole('row', { name: /fixture.pdf/ });
    grid.focus();
    await fireEvent.keyDown(grid, { key: 'PageDown' });
    await waitFor(() => expect(onActiveKey).toHaveBeenLastCalledWith('file:8'));
    expect(cursors).toEqual([undefined, 'page-2']);

    await fireEvent.keyDown(grid, { key: 'PageUp' });
    expect(onActiveKey).toHaveBeenLastCalledWith('file:7');
  });

  it('opens a file from keyboard focus and preserves containing navigation authority', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input), document.baseURI).pathname;
      if (path === '/api/v1/files/search') return Response.json(response());
      return Response.json({
        id: 7, message_id: 11, conversation_id: 21, filename: 'fixture.pdf', mime_type: 'application/pdf',
        size_bytes: 2048, content_state: 'missing_blob', content_available: false
      });
    });
    const onOpenItem = vi.fn();
    const onOpenConversation = vi.fn();
    const onSelectedKey = vi.fn();
    render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }, onOpenItem, onOpenConversation, onSelectedKey
    });

    const grid = await screen.findByRole('grid', { name: 'Files results' });
    await screen.findByRole('row', { name: /fixture.pdf/ });
    grid.focus();
    await fireEvent.keyDown(grid, { key: 'Enter' });
    expect(onSelectedKey).toHaveBeenCalledWith('file:7', undefined);
    expect(await screen.findByRole('dialog', { name: 'View fixture.pdf' })).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Open message' }));
    expect(onOpenItem).toHaveBeenCalledWith('message:11');
    await fireEvent.click(screen.getByRole('button', { name: 'More file actions' }));
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Open conversation' }));
    expect(onOpenConversation).toHaveBeenCalledWith('message:11', 11, 21);
    await waitFor(() => expect(fetchFn).toHaveBeenCalledTimes(2));
  });

  it('closes the viewer when the controlled selection is cleared by history navigation', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input), document.baseURI).pathname;
      if (path === '/api/v1/files/search') return Response.json(response());
      return Response.json({
        id: 7, message_id: 11, conversation_id: 21, filename: 'fixture.pdf', mime_type: 'application/pdf',
        size_bytes: 2048, content_state: 'missing_blob', content_available: false
      });
    });
    const view = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }, selectedKey: 'file:7'
    });
    expect(await screen.findByRole('dialog', { name: 'View fixture.pdf' })).toBeDefined();

    await view.rerender({ selectedKey: null });

    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('clears a stale viewer and shows a pending state when history selects an unloaded file', async () => {
    const first = response();
    Object.assign(first, { total_count: 2, next_cursor: 'page-2' });
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input), document.baseURI).pathname;
      if (path === '/api/v1/files/7') return Response.json({
        id: 7, message_id: 11, conversation_id: 21, filename: 'fixture.pdf', mime_type: 'application/pdf',
        size_bytes: 2048, content_state: 'missing_blob', content_available: false
      });
      return Response.json(first);
    });
    const view = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }, selectedKey: 'file:7'
    });
    expect(await screen.findByRole('dialog', { name: 'View fixture.pdf' })).toBeDefined();

    await view.rerender({ selectedKey: 'file:900' });

    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(screen.getByText('Opening file…')).toBeDefined();
    expect(screen.queryByRole('button', { name: 'Open message' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Download fixture.pdf' })).toBeNull();
  });

  it('resolves the pending viewer when the requested file arrives on a later page', async () => {
    const first = response();
    Object.assign(first, { total_count: 2, next_cursor: 'page-2' });
    const second = response();
    second.files[0] = { ...second.files[0]!, id: 900, key: 'file:900', filename: 'deep.pdf' };
    second.total_count = 2;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url, document.baseURI).pathname;
      if (path === '/api/v1/files/7' || path === '/api/v1/files/900') return Response.json({
        id: path.endsWith('900') ? 900 : 7, message_id: 11, conversation_id: 21,
        filename: path.endsWith('900') ? 'deep.pdf' : 'fixture.pdf', mime_type: 'application/pdf',
        size_bytes: 2048, content_state: 'missing_blob', content_available: false
      });
      const body = await request.clone().json() as { cursor?: string };
      return Response.json(body.cursor ? second : first);
    });
    const view = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }, selectedKey: 'file:7'
    });
    expect(await screen.findByRole('dialog', { name: 'View fixture.pdf' })).toBeDefined();

    await view.rerender({ selectedKey: 'file:900' });
    await screen.findByText('Opening file…');

    await fireEvent.scroll(screen.getByRole('grid', { name: 'Files results' }));

    expect(await screen.findByRole('dialog', { name: 'View deep.pdf' })).toBeDefined();
    expect(screen.queryByText('Opening file…')).toBeNull();
    expect(screen.queryByText('The selected file is not in the current results.')).toBeNull();
  });

  it('closes a locally opened viewer when the predicate changes and the refreshed listing excludes the file', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url, document.baseURI).pathname;
      if (path === '/api/v1/files/7') return Response.json({
        id: 7, message_id: 11, conversation_id: 21, filename: 'fixture.pdf', mime_type: 'application/pdf',
        size_bytes: 2048, content_state: 'missing_blob', content_available: false
      });
      const body = await request.clone().json() as { predicate?: { query?: string } };
      return Response.json(body.predicate?.query === 'other'
        ? { files: [], total_count: 0, cache_revision: 'cache-other', search_provenance: {} }
        : response());
    });
    const view = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }
    });
    const grid = await screen.findByRole('grid', { name: 'Files results' });
    await screen.findByRole('row', { name: /fixture.pdf/ });
    grid.focus();
    await fireEvent.keyDown(grid, { key: 'Enter' });
    expect(await screen.findByRole('dialog', { name: 'View fixture.pdf' })).toBeDefined();

    await view.rerender({
      predicate: { query: 'other', search_mode: 'full_text', filters: [], presentation: 'table' }
    });

    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('re-resolves an unchanged controlled selection against a changed predicate instead of keeping the stale viewer', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url, document.baseURI).pathname;
      if (path === '/api/v1/files/7') return Response.json({
        id: 7, message_id: 11, conversation_id: 21, filename: 'fixture.pdf', mime_type: 'application/pdf',
        size_bytes: 2048, content_state: 'missing_blob', content_available: false
      });
      const body = await request.clone().json() as { predicate?: { query?: string } };
      return Response.json(body.predicate?.query === 'other'
        ? { files: [], total_count: 0, cache_revision: 'cache-other', search_provenance: {} }
        : response());
    });
    const view = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }, selectedKey: 'file:7'
    });
    expect(await screen.findByRole('dialog', { name: 'View fixture.pdf' })).toBeDefined();

    // selectedKey stays 'file:7' while the context underneath it changes;
    // the refreshed listing excludes the file, so the viewer must close and
    // the selection settle as missing rather than keep the stale row.
    await view.rerender({
      predicate: { query: 'other', search_mode: 'full_text', filters: [], presentation: 'table' }
    });

    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('The selected file is not in the current results.');
  });

  it('shows a missing state when the listing settles without the selected file', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(input instanceof Request ? input.url : String(input), document.baseURI).pathname;
      if (path === '/api/v1/files/7') return Response.json({
        id: 7, message_id: 11, conversation_id: 21, filename: 'fixture.pdf', mime_type: 'application/pdf',
        size_bytes: 2048, content_state: 'missing_blob', content_available: false
      });
      return Response.json(response());
    });
    const view = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }, selectedKey: 'file:7'
    });
    expect(await screen.findByRole('dialog', { name: 'View fixture.pdf' })).toBeDefined();

    await view.rerender({ selectedKey: 'file:900' });

    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('The selected file is not in the current results.');
    expect(screen.queryByText('Opening file…')).toBeNull();
  });

  it('restores ascending date sort and toggles it back to descending', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json(response()));
    const onSortChange = vi.fn();
    render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'asc' }, onSortChange
    });
    await screen.findByText('fixture.pdf');

    await fireEvent.click(screen.getByRole('button', { name: 'Sort by date' }));

    expect(onSortChange).toHaveBeenCalledWith({ field: 'occurred_at', direction: 'desc' });
    await expect((fetchFn.mock.calls[0]![0] as Request).clone().json()).resolves.toMatchObject({
      sort: { field: 'occurred_at', direction: 'asc' }
    });
  });

  it.each(['network', 'http'] as const)('retries a cursor after a %s failure', async failure => {
    const first = response();
    Object.assign(first, { total_count: 2, next_cursor: 'page-2' });
    const second = response();
    second.files[0] = { ...second.files[0]!, id: 8, key: 'file:8', filename: 'recovered.pdf' };
    second.total_count = 2;
    let cursorCalls = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const body = await request.clone().json() as { cursor?: string };
      if (!body.cursor) return Response.json(first);
      cursorCalls += 1;
      if (cursorCalls === 1) {
        if (failure === 'network') throw new TypeError('temporary network failure');
        return Response.json({ error: 'analytical_cache_unavailable', message: 'Synthetic cursor cache outage.', readiness: 'absent', recovery_action: 'msgvault build-cache' }, { status: 503 });
      }
      return Response.json(second);
    });
    render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }
    });
    const grid = await screen.findByRole('grid', { name: 'Files results' });
    await screen.findByRole('row', { name: /fixture.pdf/ });
    await fireEvent.scroll(grid);
    expect((await screen.findByRole('alert')).textContent).toContain(failure === 'network' ? 'temporary network failure' : 'Synthetic cursor cache outage.');
    expect(screen.getByRole('row', { name: /fixture.pdf/ })).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Retry loading more files' }));
    expect(await screen.findByText('recovered.pdf')).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(cursorCalls).toBe(2);
  });

  it.each(['archive_revision_changed', 'search_revision_changed'])(
    'clears the cursor and offers reload when a cursor page returns 409 %s',
    async (code) => {
      const first = response();
      Object.assign(first, { total_count: 2, next_cursor: 'page-2' });
      const reloaded = response();
      reloaded.files = [
        first.files[0]!,
        { ...first.files[0]!, id: 8, key: 'file:8', filename: 'recovered.pdf' }
      ];
      reloaded.total_count = 2;
      let initialCalls = 0;
      let cursorCalls = 0;
      const fetchFn = vi.fn<typeof fetch>(async (input) => {
        const request = input instanceof Request ? input : new Request(input);
        const body = await request.clone().json() as { cursor?: string };
        if (body.cursor) {
          cursorCalls += 1;
          return Response.json(
            { error: code, message: 'Results changed under this cursor.' }, { status: 409 }
          );
        }
        initialCalls += 1;
        return Response.json(initialCalls === 1 ? first : reloaded);
      });
      render(FilesWorkspace, {
        client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
        sort: { field: 'occurred_at', direction: 'desc' }
      });
      const grid = await screen.findByRole('grid', { name: 'Files results' });
      await screen.findByRole('row', { name: /fixture.pdf/ });
      await fireEvent.scroll(grid);

      const alert = await screen.findByRole('alert');
      expect(alert.textContent).toContain('Results changed under this cursor.');
      expect(screen.getByRole('row', { name: /fixture.pdf/ })).toBeDefined();
      expect(screen.queryByRole('button', { name: 'Retry loading more files' })).toBeNull();

      // The cursor is dead: the scroll sentinel must not re-attempt it.
      await fireEvent.scroll(grid);
      expect(cursorCalls).toBe(1);

      await fireEvent.click(screen.getByRole('button', { name: 'Reload files' }));
      expect(await screen.findByText('recovered.pdf')).toBeDefined();
      expect(screen.queryByRole('alert')).toBeNull();
      expect(initialCalls).toBe(2);
      expect(cursorCalls).toBe(1);
    }
  );

  it('resumes deep-state restoration after retrying a transient cursor failure', async () => {
    const first = response();
    first.files[0] = { ...first.files[0]!, id: 1, key: 'file:1', filename: 'first.pdf' };
    Object.assign(first, { total_count: 2, next_cursor: 'page-2' });
    const second = response();
    second.files[0] = { ...second.files[0]!, id: 900, key: 'file:900', filename: 'deep.pdf' };
    second.total_count = 2;
    let cursorCalls = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url, document.baseURI).pathname;
      if (path === '/api/v1/files/900') return Response.json({
        id: 900, message_id: 11, conversation_id: 21, filename: 'deep.pdf', mime_type: 'application/pdf',
        size_bytes: 2048, content_state: 'missing_blob', content_available: false
      });
      const body = await request.clone().json() as { cursor?: string };
      if (!body.cursor) return Response.json(first);
      cursorCalls += 1;
      if (cursorCalls === 1) return Response.json({
        error: 'analytical_cache_unavailable', message: 'Synthetic cursor cache outage.',
        readiness: 'absent', recovery_action: 'msgvault build-cache'
      }, { status: 503 });
      return Response.json(second);
    });
    const onRestorationComplete = vi.fn();
    const { container } = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }, selectedKey: 'file:900',
      activeKey: 'file:900', restorationEpoch: 7, onRestorationComplete
    });

    expect((await screen.findByRole('alert')).textContent).toContain('Synthetic cursor cache outage.');
    expect(onRestorationComplete).not.toHaveBeenCalled();

    await fireEvent.click(screen.getByRole('button', { name: 'Retry loading more files' }));

    await waitFor(() => expect(onRestorationComplete).toHaveBeenCalledWith(7));
    const grid = screen.getByRole('grid', { name: 'Files results' });
    expect(grid.getAttribute('aria-activedescendant')).toBe('file-row-900');
    expect(container.querySelector('#file-row-900')).not.toBeNull();
    expect(await screen.findByRole('dialog', { name: 'View deep.pdf' })).toBeDefined();
    expect(cursorCalls).toBe(2);
  });

  it('restarts deep-state restoration against the fresh listing after a terminal cursor reload', async () => {
    const first = response();
    first.files[0] = { ...first.files[0]!, id: 1, key: 'file:1', filename: 'first.pdf' };
    Object.assign(first, { total_count: 2, next_cursor: 'page-2' });
    const reloadedFirst = response();
    reloadedFirst.files[0] = { ...reloadedFirst.files[0]!, id: 1, key: 'file:1', filename: 'first.pdf' };
    Object.assign(reloadedFirst, { total_count: 2, next_cursor: 'page-2b' });
    const reloadedSecond = response();
    reloadedSecond.files[0] = { ...reloadedSecond.files[0]!, id: 900, key: 'file:900', filename: 'deep.pdf' };
    reloadedSecond.total_count = 2;
    let initialCalls = 0;
    let deadCursorCalls = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url, document.baseURI).pathname;
      if (path === '/api/v1/files/900') return Response.json({
        id: 900, message_id: 11, conversation_id: 21, filename: 'deep.pdf', mime_type: 'application/pdf',
        size_bytes: 2048, content_state: 'missing_blob', content_available: false
      });
      const body = await request.clone().json() as { cursor?: string };
      if (body.cursor === 'page-2') {
        deadCursorCalls += 1;
        return Response.json(
          { error: 'archive_revision_changed', message: 'Results changed under this cursor.' },
          { status: 409 }
        );
      }
      if (body.cursor === 'page-2b') return Response.json(reloadedSecond);
      initialCalls += 1;
      return Response.json(initialCalls === 1 ? first : reloadedFirst);
    });
    const onRestorationComplete = vi.fn();
    const { container } = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }, selectedKey: 'file:900',
      activeKey: 'file:900', restorationEpoch: 9, onRestorationComplete
    });

    expect((await screen.findByRole('alert')).textContent).toContain('Results changed under this cursor.');
    expect(onRestorationComplete).not.toHaveBeenCalled();
    expect(screen.queryByRole('button', { name: 'Retry loading more files' })).toBeNull();

    await fireEvent.click(screen.getByRole('button', { name: 'Reload files' }));

    await waitFor(() => expect(onRestorationComplete).toHaveBeenCalledWith(9));
    const grid = screen.getByRole('grid', { name: 'Files results' });
    expect(grid.getAttribute('aria-activedescendant')).toBe('file-row-900');
    expect(container.querySelector('#file-row-900')).not.toBeNull();
    expect(await screen.findByRole('dialog', { name: 'View deep.pdf' })).toBeDefined();
    expect(initialCalls).toBe(2);
    expect(deadCursorCalls).toBe(1);
  });

  it('shows a consistency failure beside loaded rows and recovers via reload', async () => {
    const first = response();
    Object.assign(first, { total_count: 2, next_cursor: 'page-2' });
    const drifted = response();
    drifted.files[0] = { ...drifted.files[0]!, id: 8, key: 'file:8', filename: 'drifted.pdf' };
    drifted.cache_revision = 'cache-files-b';
    const reloaded = response();
    reloaded.files = [
      first.files[0]!,
      { ...first.files[0]!, id: 8, key: 'file:8', filename: 'recovered.pdf' }
    ];
    reloaded.total_count = 2;
    reloaded.cache_revision = 'cache-files-b';
    let initialCalls = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const body = await request.clone().json() as { cursor?: string };
      if (body.cursor) return Response.json(drifted);
      initialCalls += 1;
      return Response.json(initialCalls === 1 ? first : reloaded);
    });
    render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }
    });
    const grid = await screen.findByRole('grid', { name: 'Files results' });
    await screen.findByRole('row', { name: /fixture.pdf/ });
    await fireEvent.scroll(grid);

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Results changed while loading another page. Reload this view.');
    expect(screen.getByRole('row', { name: /fixture.pdf/ })).toBeDefined();

    await fireEvent.click(screen.getByRole('button', { name: 'Reload files' }));
    expect(await screen.findByText('recovered.pdf')).toBeDefined();
    expect(screen.getByText('fixture.pdf')).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(initialCalls).toBe(2);
  });

  it('ignores a cursor failure from a superseded request', async () => {
    const first = response();
    first.files[0] = { ...first.files[0]!, filename: 'first.pdf' };
    Object.assign(first, { total_count: 2, next_cursor: 'page-2' });
    const fresh = response();
    fresh.files[0] = { ...fresh.files[0]!, id: 9, key: 'file:9', filename: 'fresh.pdf' };
    let rejectCursor: ((cause: unknown) => void) | undefined;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const body = await request.clone().json() as { cursor?: string; filename_query?: string };
      if (body.cursor) return new Promise<Response>((_, reject) => { rejectCursor = reject; });
      return Response.json(body.filename_query ? fresh : first);
    });
    const view = render(FilesWorkspace, {
      client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
      sort: { field: 'occurred_at', direction: 'desc' }
    });
    const grid = await screen.findByRole('grid', { name: 'Files results' });
    await screen.findByRole('row', { name: /first.pdf/ });
    await fireEvent.scroll(grid);
    await waitFor(() => expect(rejectCursor).toBeDefined());

    await view.rerender({ filenameQuery: 'fresh' });
    await screen.findByRole('row', { name: /fresh.pdf/ });
    rejectCursor!(new TypeError('stale cursor failure'));
    await new Promise((resolve) => setTimeout(resolve, 0));

    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.queryByText(/stale cursor failure/)).toBeNull();
    expect(screen.getByRole('row', { name: /fresh.pdf/ })).toBeDefined();
  });

  describe('controls and rows', () => {
    function renderFiles(props: Record<string, unknown> = {}) {
      const fetchFn = vi.fn<typeof fetch>(async () => Response.json(personResponse()));
      return render(FilesWorkspace, {
        client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
        sort: { field: 'occurred_at', direction: 'desc' }, ...props
      });
    }

    function typeCheckboxLabels(): string[] {
      return ['Images', 'PDFs', 'Audio', 'Video', 'Text', 'Documents', 'Archives', 'Other'].filter(label => screen.queryByRole('checkbox', { name: label }) !== null);
    }

    it.each([
      ['media', ['Images', 'Video']],
      ['files', ['PDFs', 'Audio', 'Text', 'Documents', 'Archives', 'Other']]
    ] as const)('limits a person %s Type checkboxes to its own families', async (personPresentation, expected) => {
      renderFiles({ identityScope: { kind: 'person', id: 1 }, personPresentation });
      expect(typeCheckboxLabels()).toEqual(expected);
    });

    it('keeps the fusion score out of the row text and labels unchecked content', async () => {
      const base = response();
      const fetchFn = vi.fn<typeof fetch>(async () => Response.json({
        ...base,
        files: [{ ...base.files[0]!, content_state: 'unverified', search_explain: { rrf: 0.0123 } }]
      }));
      render(FilesWorkspace, {
        client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' },
        sort: { field: 'occurred_at', direction: 'desc' }
      });
      const row = await screen.findByRole('row', { name: /fixture.pdf/ });
      expect(row.textContent).not.toContain('RRF');
      expect(within(row).getByText('fixture.pdf').closest('[role="gridcell"]')?.getAttribute('title'))
        .toBe('Match score 0.0123');
      expect(within(row).getByText('Not checked')).toBeDefined();
    });

    it('shows a readable type and keeps the raw MIME type in the title', async () => {
      renderFiles();
      const row = await screen.findByRole('row', { name: /fixture.pdf/ });
      const type = within(row).getByText('PDF');
      expect(type.getAttribute('title')).toBe('application/pdf');
      expect(within(row).queryByText('application/pdf')).toBeNull();
    });

    it('opens the containing item from its row without opening the viewer', async () => {
      const onOpenItem = vi.fn();
      const onSelectedKey = vi.fn();
      renderFiles({ onOpenItem, onSelectedKey });
      await screen.findByText('fixture.pdf');

      await fireEvent.click(screen.getByRole('button', { name: 'Open containing item Containing item' }));
      expect(onOpenItem).toHaveBeenCalledWith('message:11');
      expect(onSelectedKey).not.toHaveBeenCalled();
      expect(screen.queryByRole('dialog')).toBeNull();
    });

    it('shows the containing item as text when there is nowhere to open it', async () => {
      renderFiles();
      const row = await screen.findByRole('row', { name: /fixture.pdf/ });
      expect(within(row).getByText('Containing item')).toBeDefined();
      expect(within(row).queryByRole('button')).toBeNull();
    });

    it('leaves the landmark to the shell when embedded without a header', async () => {
      renderFiles({ embedded: true, showHeader: false });
      await screen.findByText('fixture.pdf');
      expect(screen.queryByRole('region', { name: 'Files' })).toBeNull();
      expect(screen.queryByRole('main', { name: 'Files' })).toBeNull();
    });

    it('keeps its own region when embedded with a header', async () => {
      renderFiles({ embedded: true, identityScope: { kind: 'person', id: 1 } });
      expect(await screen.findByRole('region', { name: 'Files' })).toBeDefined();
    });
  });

  it('reports embedded filename edits and appends Type choices to current families', async () => {
    const client = createAPIClient(async () => Response.json(personResponse()));
    const onFilenameQueryChange = vi.fn(), onMIMEFamiliesChange = vi.fn();
    const view = render(FilesWorkspace, { client, embedded: true, identityScope: { kind: 'person', id: 42 }, personPresentation: 'files', predicate: { filters: [] }, sort: { field: 'occurred_at', direction: 'desc' }, filenameQuery: 'old', mimeFamilies: ['pdf', 'text'], onFilenameQueryChange, onMIMEFamiliesChange });
    await screen.findByText('fixture.pdf');
    await fireEvent.input(screen.getByRole('searchbox', { name: 'Filter filename' }), { target: { value: 'budget' } });
    expect(onFilenameQueryChange).toHaveBeenCalledWith('budget');
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Audio' }));
    expect(onMIMEFamiliesChange).toHaveBeenCalledWith(['pdf', 'text', 'audio']);
    await fireEvent.click(screen.getByRole('checkbox', { name: 'PDFs' }));
    expect(onMIMEFamiliesChange).toHaveBeenCalledWith(['text']);
    await view.rerender({ mimeFamilies: ['pdf'] });
    expect((screen.getByRole('checkbox', { name: 'PDFs' }) as HTMLInputElement).disabled).toBe(true);
  });
});

it.each([false, true])('handles a pending page when stepping back: %s', async (stepBack) => {
  const first = response().files[0]!;
  const rows = Array.from({ length: 8 }, (_, i) => ({ ...first, id: 7 + i, key: `file:${7 + i}`, filename: `file-${i}.txt` }));
  let release: (value: Response) => void = () => {};
  const nextPage = new Promise<Response>((resolve) => { release = resolve; });
  let cursorCalls = 0;
  const onSelectedKey = vi.fn();
  const onActiveKey = vi.fn();
  const fetchFn = vi.fn<typeof fetch>(async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (new URL(request.url).pathname.endsWith('/files/search')) {
      const body = await request.clone().json();
      if (body.cursor) { cursorCalls++; return nextPage; }
      return Response.json({ ...response(), files: rows, total_count: 9, next_cursor: 'page-2' });
    }
    return Response.json({ ...first, content_state: 'metadata_only' });
  });
  renderReady({ client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' }, sort: { field: 'occurred_at', direction: 'desc' }, onSelectedKey, onActiveKey });
  const grid = await screen.findByRole('grid', { name: 'Files results' });
  await screen.findByText('file-0.txt');
  await fireEvent.keyDown(grid, { key: 'Enter' });
  expect(screen.getByRole('button', { name: 'Previous file' }).hasAttribute('disabled')).toBe(true);
  for (let i = 1; i < 8; i++) {
    await fireEvent.click(screen.getByRole('button', { name: 'Next file' }));
    await waitFor(() => expect(onSelectedKey).toHaveBeenLastCalledWith(`file:${7 + i}`, { replace: true }));
  }
  expect(cursorCalls).toBe(1);
  await fireEvent.click(screen.getByRole('button', { name: 'Next file' }));
  expect(onSelectedKey).toHaveBeenLastCalledWith('file:14', { replace: true });
  if (stepBack) {
    await fireEvent.click(screen.getByRole('button', { name: 'Previous file' }));
    await screen.findByRole('dialog', { name: 'View file-6.txt' });
  }
  release(Response.json({ ...response(), files: [{ ...first, id: 15, key: 'file:15', filename: 'page-two.txt' }], total_count: 9 }));
  if (stepBack) {
    await waitFor(() => expect(screen.getByText('page-two.txt')).toBeDefined());
    expect(onActiveKey).toHaveBeenLastCalledWith('file:13');
    await fireEvent.click(screen.getByRole('button', { name: 'Close file viewer' }));
    await fireEvent.keyDown(grid, { key: 'Enter' });
    expect(await screen.findByRole('dialog', { name: 'View file-6.txt' })).toBeDefined();
  } else {
    await waitFor(() => expect(onSelectedKey).toHaveBeenLastCalledWith('file:15', { replace: true }));
  }
  expect(cursorCalls).toBe(1);
});
it('leaves recovery with the list and keeps the boundary notice after Previous', async () => {
  const first = response().files[0]!;
  const second = { ...first, id: 8, key: 'file:8', filename: 'second.txt' };
  const fetchFn = vi.fn<typeof fetch>(async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (new URL(request.url).pathname.endsWith('/files/search')) {
      const body = await request.json();
      if (body.cursor) return Response.json({ message: 'Page unavailable' }, { status: 503 });
      return Response.json({ ...response(), files: [first, second], total_count: 3, next_cursor: 'page-2' });
    }
    return Response.json({ ...(new URL(request.url).pathname.endsWith('/8') ? second : first), content_state: 'metadata_only' });
  });
  renderReady({ client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' }, sort: { field: 'occurred_at', direction: 'desc' } });
  const grid = await screen.findByRole('grid', { name: 'Files results' });
  await screen.findByText('fixture.pdf');
  await fireEvent.scroll(grid);
  await screen.findByRole('alert');
  await fireEvent.keyDown(grid, { key: 'Enter' });
  let dialog = await screen.findByRole('dialog', { name: 'View fixture.pdf' });
  expect(vi.mocked(FileViewer).mock.calls.at(-1)![1]).toMatchObject({ notice: '', canStepForward: true });
  await fireEvent.click(within(dialog).getByRole('button', { name: 'Next file' }));
  dialog = await screen.findByRole('dialog', { name: 'View second.txt' });
  await waitFor(() => expect(vi.mocked(FileViewer).mock.calls.at(-1)![1]).toMatchObject({ notice: 'Page unavailable', canStepForward: false }));
  await fireEvent.click(within(dialog).getByRole('button', { name: 'Previous file' }));
  dialog = await screen.findByRole('dialog', { name: 'View fixture.pdf' });
  await waitFor(() => expect(vi.mocked(FileViewer).mock.calls.at(-1)![1]).toMatchObject({ notice: '', canStepForward: true }));
  await fireEvent.click(within(dialog).getByRole('button', { name: 'Next file' }));
  await screen.findByRole('dialog', { name: 'View second.txt' });
  await waitFor(() => expect(vi.mocked(FileViewer).mock.calls.at(-1)![1]).toMatchObject({ notice: 'Page unavailable', canStepForward: false }));

});

it('steps after a pending page when the URL controls the current file', async () => {
  const first = response().files[0]!;
  const second = { ...first, id: 8, key: 'file:8', filename: 'next.txt' };
  let release: (response: Response) => void = () => {};
  let cursorCalls = 0;
  const pending = new Promise<Response>((resolve) => release = resolve);
  const fetchFn = vi.fn<typeof fetch>(async (input, init) => {
    const request = input instanceof Request ? input : new Request(input, init);
    if (new URL(request.url).pathname.endsWith('/files/search')) {
      const body = await request.json();
      if (body.cursor) { cursorCalls++; return pending; }
      return Response.json({ ...response(), total_count: 2, next_cursor: 'page-2' });
    }
    return Response.json({ ...(new URL(request.url).pathname.endsWith('/8') ? second : first), content_state: 'metadata_only' });
  });
  const onSelectedKey = vi.fn();
  renderReady({ client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' }, sort: { field: 'occurred_at', direction: 'desc' }, selectedKey: 'file:7', activeKey: 'file:8', restorationEpoch: 1, onSelectedKey });
  const dialog = await screen.findByRole('dialog', { name: 'View fixture.pdf' });
  await fireEvent.click(within(dialog).getByRole('button', { name: 'Next file' }));
  release(Response.json({ ...response(), files: [second], total_count: 2 }));
  expect(await screen.findByRole('dialog', { name: 'View next.txt' })).toBeDefined();
  expect(onSelectedKey).toHaveBeenCalledWith('file:8', { replace: true });
  expect(cursorCalls).toBe(1);
});

it('returns focus to the last file viewed in the media gallery', async () => {
  const first = { ...personResponse().files[0]!, filename: 'first.png', mime_type: 'image/png', mime_family: 'image', content_state: 'metadata_only', content_available: false };
  const second = { ...first, id: 8, key: 'file:8', filename: 'second.png' };
  const fetchFn = vi.fn<typeof fetch>(async (input) => {
    const path = new URL(input instanceof Request ? input.url : String(input), document.baseURI).pathname;
    if (path.endsWith('/files/search')) return Response.json({ ...personResponse(), files: [first, second], total_count: 2 });
    return Response.json({ ...(path.endsWith('/8') ? second : first), content_state: 'metadata_only' });
  });
  render(FilesWorkspace, { client: createAPIClient(fetchFn), predicate: { filters: [], presentation: 'table' }, identityScope: { kind: 'person', id: 1 }, personPresentation: 'media', sort: { field: 'occurred_at', direction: 'desc' } });
  await fireEvent.click(await screen.findByRole('button', { name: 'Open first.png' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Next file' }));
  await screen.findByRole('dialog', { name: 'View second.png' });
  await fireEvent.click(screen.getByRole('button', { name: 'Close file viewer' }));
  await waitFor(() => expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Open second.png' })));
});

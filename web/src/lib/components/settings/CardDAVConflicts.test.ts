import { requestOf } from '../../directory/entity-fixtures.test-support';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { createAPIClient } from '../../api/client';
import { CardDAVConflictsController } from '../../carddav/conflicts-controller.svelte';
import CardDAVConflicts from './CardDAVConflicts.svelte';
import CardDAVSettingsWorkspace from './CardDAVSettingsWorkspace.svelte';

const forbidden = {
  raw_vcard: 'BEGIN:VCARD\nFN:FORBIDDEN-VCARD\nEND:VCARD',
  url: 'https://forbidden-url.example.test/dav',
  href: '/forbidden-href/contact.vcf',
  etag: 'forbidden-etag',
  hash: 'forbidden-hash',
  uid: 'forbidden-uid',
  header: 'Authorization: forbidden-header',
  credential: 'forbidden-credential'
};

function listItem(id: number, overrides: Record<string, unknown> = {}) {
  return {
    id,
    address_book: { id: 7, name: 'Synthetic contacts', ...forbidden },
    status: 'unresolved',
    local_state: 'present',
    remote_state: 'deleted',
    allowed_resolutions: ['keep_local', 'keep_remote'],
    updated_at: '2026-08-28T10:00:00Z',
    ...forbidden,
    ...overrides
  };
}

function contactSummary(state: 'present' | 'deleted' | 'unavailable', overrides: Record<string, unknown> = {}) {
  return { state, emails: [], phones: [], ...forbidden, ...overrides };
}

function conflictDetail(id: number, overrides: Record<string, unknown> = {}) {
  return {
    id,
    address_book: { id: 7, name: 'Synthetic contacts', ...forbidden },
    status: 'unresolved',
    base: contactSummary('present', {
      display_name: 'Synthetic Contact',
      emails: ['contact@example.test'],
      phones: ['+1 555 0100'],
      truncated: true
    }),
    local: contactSummary('deleted', { display_name: 'MUST-NOT-RENDER-LOCAL' }),
    remote: contactSummary('unavailable', { emails: ['must-not-render@example.test'] }),
    allowed_resolutions: ['keep_remote'],
    created_at: '2026-08-27T10:00:00Z',
    updated_at: '2026-08-28T10:00:00Z',
    ...forbidden,
    ...overrides
  };
}

function deferredResponse() {
  let resolve!: (response: Response) => void;
  const promise = new Promise<Response>((settle) => { resolve = settle; });
  return { promise, resolve };
}

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe('CardDAVConflicts', () => {
  it('waits for runtime availability to open a deep link and does not replay focus after a closed decision and status recovery', async () => {
    vi.useFakeTimers();
    let available = false;
    let detailReads = 0;
    const onCardDAVRequestConsumed = vi.fn();
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/connections')) return Response.json({ connections: [] });
      if (path.endsWith('/status')) return Response.json({
        configured: true, available, credential_configured: true, enabled: true,
        scheduled: false, schedule: '', active: {
          id: 8, trigger: 'manual', full: false, state: 'running', started_at: '2026-08-28T10:00:00Z',
          books: 1, created: 0, updated: 0, removed: 0
        }
      });
      if (path.endsWith('/books')) return Response.json({ books: [] });
      if (path.endsWith('/runs')) return Response.json({ runs: [] });
      if (path.endsWith('/conflicts')) return Response.json({ conflicts: [listItem(41)] });
      if (path.endsWith('/conflicts/41')) {
        detailReads += 1;
        return Response.json(conflictDetail(41));
      }
      throw new Error(`Unexpected ${request.method} ${path}`);
    });
    const rendered = render(CardDAVSettingsWorkspace, {
      client: createAPIClient(fetchFn), settings: [],
      cardDAVRequest: { conflictID: 41, key: 1 }, onCardDAVRequestConsumed
    });
    await vi.advanceTimersByTimeAsync(0);
    expect(screen.getByText('Runtime unavailable')).toBeDefined();
    expect(detailReads).toBe(0);
    expect(onCardDAVRequestConsumed).not.toHaveBeenCalled();

    available = true;
    await vi.advanceTimersByTimeAsync(500);
    const heading = screen.getByRole('heading', { name: 'Conflict comparison' });
    expect(document.activeElement).toBe(heading);
    expect(detailReads).toBe(1);
    expect(onCardDAVRequestConsumed.mock.calls).toEqual([[1]]);

    await fireEvent.click(screen.getByRole('button', { name: 'Use address book version' }));
    await fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Cancel' }));
    const accountControl = screen.getByRole('button', { name: 'Test CardDAV connection' });
    accountControl.focus();
    expect(document.activeElement).toBe(accountControl);
    available = false;
    document.dispatchEvent(new Event('visibilitychange'));
    await vi.advanceTimersByTimeAsync(500);
    expect(screen.queryByRole('heading', { name: 'Conflict comparison' })).toBeNull();
    available = true;
    document.dispatchEvent(new Event('visibilitychange'));
    await vi.advanceTimersByTimeAsync(500);
    expect(screen.getByRole('heading', { name: 'Conflict comparison' })).toBeDefined();

    expect(screen.queryByRole('dialog')).toBeNull();
    expect(detailReads).toBe(1);
    expect(onCardDAVRequestConsumed.mock.calls).toEqual([[1]]);
    expect(document.activeElement).toBe(accountControl);
    rendered.unmount();
  });

  it('renders safe comparison summaries and keeps comparison identity separate from address book labels', async () => {
    let bookName = 'Synthetic contacts';
    const addressBook = () => ({ id: 7, name: bookName, ...forbidden });
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(requestOf(input).url).pathname;
      if (path.endsWith('/41')) return Response.json(conflictDetail(41, { address_book: addressBook() }));
      return Response.json({ conflicts: [listItem(41, { address_book: addressBook() })] });
    });
    const controller = new CardDAVConflictsController(createAPIClient(fetchFn));
    await controller.load();
    const rendered = render(CardDAVConflicts, { controller });

    await fireEvent.click(screen.getByRole('button', { name: `Review conflict 41 in ${bookName}` }));
    const detail = await screen.findByRole('region', { name: 'Contact conflict 41 comparison' });

    expect(within(detail).getAllByRole('heading').map((heading) => heading.textContent)).toEqual(['Last synced version', 'msgvault', bookName]);
    expect(within(detail).getByText('Synthetic Contact')).toBeDefined();
    expect(within(detail).getByText('contact@example.test')).toBeDefined();
    expect(within(detail).getByText('+1 555 0100')).toBeDefined();
    expect(within(detail).getByText('Additional name, email, or phone values are not shown.')).toBeDefined();
    expect(within(detail).getByText('Marked for removal from the address book.')).toBeDefined();
    expect(within(detail).getByText('Contact details unavailable.')).toBeDefined();
    expect(screen.getByText('Only display name, email addresses, and phone numbers are shown. Your choice also applies to contact details not shown here.')).toBeDefined();
    expect(screen.getByRole('button', { name: 'Use address book version' })).toBeDefined();
    expect(screen.queryByRole('button', { name: 'Use msgvault version' })).toBeNull();
    expect(rendered.container.textContent).not.toMatch(/FORBIDDEN-VCARD|MUST-NOT-RENDER|must-not-render/i);
    expect(rendered.container.innerHTML).not.toMatch(/forbidden-(?:url|href|etag|hash|uid|header|credential)/i);
    for (bookName of ['msgvault', 'Last synced version']) {
      await controller.load();
      await fireEvent.click(screen.getByRole('button', { name: `Review conflict 41 in ${bookName}` }));
      await waitFor(() => expect(within(detail).getAllByRole('heading').map((heading) => heading.textContent))
        .toEqual(['Last synced version', 'msgvault', bookName]));
    }
    controller.destroy();
  });

  it('shows honest empty safe fields and no actions for a resolved detail', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(requestOf(input).url).pathname;
      if (path.endsWith('/52')) return Response.json(conflictDetail(52, {
        status: 'resolved',
        resolution: 'keep_local',
        resolved_at: '2026-08-28T11:00:00Z',
        base: contactSummary('present'),
        local: contactSummary('present'),
        remote: contactSummary('present'),
        allowed_resolutions: []
      }));
      return Response.json({ conflicts: [listItem(52, { status: 'resolved', allowed_resolutions: [] })] });
    });
    const controller = new CardDAVConflictsController(createAPIClient(fetchFn));
    await controller.load();
    render(CardDAVConflicts, { controller });

    await fireEvent.click(screen.getByRole('button', { name: 'Review conflict 52 in Synthetic contacts' }));
    await screen.findByRole('region', { name: 'Contact conflict 52 comparison' });

    expect(screen.getAllByText('No display name')).toHaveLength(3);
    expect(screen.getAllByText('No email addresses')).toHaveLength(3);
    expect(screen.getAllByText('No phone numbers')).toHaveLength(3);
    expect(screen.getByText('Resolved using the msgvault version.')).toBeDefined();
    expect(screen.queryByRole('button', { name: /Use (?:msgvault|address book) version/ })).toBeNull();
    controller.destroy();
  });

  it.each(['http', 'transport'])('renders loading, fixed %s error, GET-only retry, and empty queue states', async (failure) => {
    const first = deferredResponse();
    let listReads = 0;
    const fetchFn = vi.fn<typeof fetch>(async () => {
      listReads += 1;
      if (listReads === 1) {
        if (failure === 'transport') throw new TypeError('synthetic connection reset');
        return first.promise;
      }
      return Response.json({ conflicts: [] });
    });
    const controller = new CardDAVConflictsController(createAPIClient(fetchFn));
    const rendered = render(CardDAVConflicts, { controller });

    expect(screen.getByLabelText('Contact conflicts').getAttribute('aria-busy')).toBe('true');
    expect(screen.getByText('Loading contact conflicts…')).toBeDefined();
    const load = controller.load();
    if (failure === 'http') first.resolve(Response.json({ error: 'unavailable', message: forbidden.credential }, { status: 503 }));
    await load;
    expect((await screen.findByRole('alert')).textContent).toContain('Unable to load contact conflicts.');
    expect(rendered.container.textContent).not.toContain(forbidden.credential);

    await fireEvent.click(screen.getByRole('button', { name: 'Retry contact conflicts' }));
    expect(await screen.findByText('No contact conflicts.')).toBeDefined();
    expect(listReads).toBe(2);
    controller.destroy();
  });

  it('renders typed unavailable as optional setup without detail or mutation, shows a failed Retry, and recovers on the next', async () => {
    let configured = false;
    let offline = false;
    const requests: Array<{ method: string; path: string }> = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      requests.push({ method: request.method, path });
      if (path === '/api/v1/carddav/conflicts') {
        if (offline) throw new TypeError('Failed to fetch');
        if (!configured) {
          return Response.json({ error: 'carddav_unavailable', message: forbidden.credential }, { status: 503 });
        }
        return Response.json({ conflicts: [listItem(41)] });
      }
      if (path === '/api/v1/carddav/conflicts/41') return Response.json(conflictDetail(41));
      throw new Error(`Unexpected ${request.method} ${path}`);
    });
    const controller = new CardDAVConflictsController(createAPIClient(fetchFn));
    await controller.load();
    const rendered = render(CardDAVConflicts, { controller });

    expect(screen.getByText('Contact conflicts unavailable.')).toBeDefined();
    expect(screen.getByText('Check your address-book connection in Settings.')).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Retry contact conflicts' })).toBeNull();
    expect(rendered.container.textContent).not.toContain(forbidden.credential);
    expect(requests).toEqual([{ method: 'GET', path: '/api/v1/carddav/conflicts' }]);

    offline = true;
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText('Unable to load contact conflicts.')).toBeDefined();
    expect(screen.queryByText('Check your address-book connection in Settings.')).toBeNull();

    offline = false;
    configured = true;
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await fireEvent.click(await screen.findByRole('button', { name: 'Review conflict 41 in Synthetic contacts' }));
    expect(await screen.findByRole('region', { name: 'Contact conflict 41 comparison' })).toBeDefined();
    expect(requests).toEqual([
      { method: 'GET', path: '/api/v1/carddav/conflicts' },
      { method: 'GET', path: '/api/v1/carddav/conflicts' },
      { method: 'GET', path: '/api/v1/carddav/conflicts' },
      { method: 'GET', path: '/api/v1/carddav/conflicts/41' }
    ]);
    controller.destroy();
  });

  it('moves focus to the unavailable status when an in-queue request replaces the focused surface', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(requestOf(input).url).pathname;
      if (path === '/api/v1/carddav/conflicts') {
        return Response.json({ conflicts: [listItem(41)] });
      }
      if (path === '/api/v1/carddav/conflicts/41') {
        return Response.json({ error: 'carddav_unavailable' }, { status: 503 });
      }
      throw new Error(`Unexpected ${path}`);
    });
    const controller = new CardDAVConflictsController(createAPIClient(fetchFn));
    await controller.load();
    render(CardDAVConflicts, { controller });

    const row = screen.getByRole('button', { name: 'Review conflict 41 in Synthetic contacts' });
    row.focus();
    expect(document.activeElement).toBe(row);
    await fireEvent.click(row);

    const status = await screen.findByRole('status', { name: 'Contact conflicts unavailable.' });
    await waitFor(() => expect(document.activeElement).toBe(status));
    expect(document.activeElement?.isConnected).toBe(true);
    expect(screen.getAllByRole('status', { name: 'Contact conflicts unavailable.' })).toHaveLength(1);
    controller.destroy();
  });

  it('does not steal focus when unavailable is the initial surface state', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => (
      Response.json({ error: 'carddav_unavailable' }, { status: 503 })
    ));
    const controller = new CardDAVConflictsController(createAPIClient(fetchFn));
    await controller.load();
    render(CardDAVConflicts, { controller });

    const status = screen.getByRole('status', { name: 'Contact conflicts unavailable.' });
    expect(document.activeElement).not.toBe(status);
    expect(screen.getAllByRole('status', { name: 'Contact conflicts unavailable.' })).toHaveLength(1);
    controller.destroy();
  });

  it('does not reclaim focus after an ordinary null-target departure from the available surface', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(requestOf(input).url).pathname;
      if (path === '/api/v1/carddav/conflicts') return Response.json({ conflicts: [listItem(41)] });
      if (path === '/api/v1/carddav/conflicts/41') {
        return Response.json({ error: 'carddav_unavailable' }, { status: 503 });
      }
      throw new Error(`Unexpected ${path}`);
    });
    const controller = new CardDAVConflictsController(createAPIClient(fetchFn));
    await controller.load();
    render(CardDAVConflicts, { controller });

    const row = screen.getByRole('button', { name: 'Review conflict 41 in Synthetic contacts' });
    row.focus();
    row.blur();
    expect(document.activeElement).not.toBe(row);
    await controller.select(41);

    const status = await screen.findByRole('status', { name: 'Contact conflicts unavailable.' });
    expect(document.activeElement).not.toBe(status);
    controller.destroy();
  });

  it('does not overwrite focus moved outside while an unavailable response is pending', async () => {
    const detail = deferredResponse();
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(requestOf(input).url).pathname;
      if (path === '/api/v1/carddav/conflicts') return Response.json({ conflicts: [listItem(41)] });
      if (path === '/api/v1/carddav/conflicts/41') return detail.promise;
      throw new Error(`Unexpected ${path}`);
    });
    const controller = new CardDAVConflictsController(createAPIClient(fetchFn));
    await controller.load();
    render(CardDAVConflicts, { controller });
    const outside = document.createElement('button');
    outside.textContent = 'Outside conflict surface';
    document.body.append(outside);

    const row = screen.getByRole('button', { name: 'Review conflict 41 in Synthetic contacts' });
    row.focus();
    const selection = controller.select(41);
    outside.focus();
    detail.resolve(Response.json({ error: 'carddav_unavailable' }, { status: 503 }));
    await selection;

    await screen.findByRole('status', { name: 'Contact conflicts unavailable.' });
    await waitFor(() => expect(document.activeElement).toBe(outside));
    outside.remove();
    controller.destroy();
  });

  it('does not overwrite connected external focus moved after unavailable replacement renders', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL(requestOf(input).url).pathname;
      if (path === '/api/v1/carddav/conflicts') return Response.json({ conflicts: [listItem(41)] });
      if (path === '/api/v1/carddav/conflicts/41') {
        return Response.json({ error: 'carddav_unavailable' }, { status: 503 });
      }
      throw new Error(`Unexpected ${path}`);
    });
    const controller = new CardDAVConflictsController(createAPIClient(fetchFn));
    await controller.load();
    render(CardDAVConflicts, { controller });
    const outside = document.createElement('button');
    outside.textContent = 'External race target';
    document.body.append(outside);
    let unavailableFocusEvents = 0;
    const recordUnavailableFocus = (event: FocusEvent) => {
      if (event.target instanceof Element && event.target.matches(
        '[role="status"][aria-label="Contact conflicts unavailable."]'
      )) unavailableFocusEvents += 1;
    };
    document.addEventListener('focusin', recordUnavailableFocus);
    const observer = new MutationObserver(() => {
      const renderedStatus = document.querySelector(
        '[role="status"][aria-label="Contact conflicts unavailable."]'
      );
      if (renderedStatus) outside.focus();
    });
    observer.observe(document.body, { childList: true, subtree: true });

    const row = screen.getByRole('button', { name: 'Review conflict 41 in Synthetic contacts' });
    row.focus();
    await fireEvent.click(row);

    await screen.findByRole('status', { name: 'Contact conflicts unavailable.' });
    await waitFor(() => expect(document.activeElement).toBe(outside));
    expect(unavailableFocusEvents).toBe(0);
    observer.disconnect();
    document.removeEventListener('focusin', recordUnavailableFocus);
    outside.remove();
    controller.destroy();
  });

  it('moves modal-owned focus to unavailable status when ambiguous resolution reconciliation loses CardDAV', async () => {
    let resolving = false;
    let posts = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (request.method === 'POST') {
        posts += 1;
        resolving = true;
        return Response.json({ error: 'carddav_write_failed' }, { status: 503 });
      }
      if (resolving) return Response.json({ error: 'carddav_unavailable' }, { status: 503 });
      if (path === '/api/v1/carddav/conflicts') return Response.json({ conflicts: [listItem(41)] });
      if (path === '/api/v1/carddav/conflicts/41') return Response.json(conflictDetail(41));
      throw new Error(`Unexpected ${request.method} ${path}`);
    });
    const controller = new CardDAVConflictsController(createAPIClient(fetchFn));
    await controller.load();
    render(CardDAVConflicts, { controller });

    await fireEvent.click(screen.getByRole('button', { name: 'Review conflict 41 in Synthetic contacts' }));
    await fireEvent.click(await screen.findByRole('button', { name: 'Use address book version' }));
    const dialog = screen.getByRole('dialog', { name: 'Use address book version' });
    const confirm = within(dialog).getByRole('button', { name: 'Use address book version' });
    confirm.focus();
    expect(document.activeElement).toBe(confirm);
    await fireEvent.click(confirm);

    const status = await screen.findByRole('status', { name: 'Contact conflicts unavailable.' });
    await waitFor(() => expect(document.activeElement).toBe(status));
    expect(posts).toBe(1);
    controller.destroy();
  });

  it('clears an open decision intent across unavailable and requires a fresh choice after recovery', async () => {
    let configured = true;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (path === '/api/v1/carddav/conflicts') {
        return configured
          ? Response.json({ conflicts: [listItem(41)] })
          : Response.json({ error: 'carddav_unavailable' }, { status: 503 });
      }
      if (path === '/api/v1/carddav/conflicts/41') return Response.json(conflictDetail(41));
      throw new Error(`Unexpected ${request.method} ${path}`);
    });
    const controller = new CardDAVConflictsController(createAPIClient(fetchFn));
    await controller.load();
    render(CardDAVConflicts, { controller });
    await fireEvent.click(screen.getByRole('button', { name: 'Review conflict 41 in Synthetic contacts' }));
    await fireEvent.click(await screen.findByRole('button', { name: 'Use address book version' }));
    expect(screen.getByRole('dialog')).toBeDefined();

    configured = false;
    await controller.retryList();
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(screen.getByText('Contact conflicts unavailable.')).toBeDefined();

    configured = true;
    await controller.load();
    await fireEvent.click(await screen.findByRole('button', { name: 'Review conflict 41 in Synthetic contacts' }));
    expect(await screen.findByRole('button', { name: 'Use address book version' })).toBeDefined();
    expect(screen.queryByRole('dialog')).toBeNull();

    await fireEvent.click(screen.getByRole('button', { name: 'Use address book version' }));
    expect(screen.getByRole('dialog')).toBeDefined();
    controller.destroy();
  });

  it('removes a resolved row, announces the exact receipt once, and focuses the next connected row', async () => {
    let posts = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (request.method === 'POST') {
        posts += 1;
        return Response.json({ id: 41, status: 'resolved', resolution: 'keep_remote' });
      }
      if (path.endsWith('/41')) return Response.json(conflictDetail(41));
      return Response.json({ conflicts: [listItem(41), listItem(42)] });
    });
    const controller = new CardDAVConflictsController(createAPIClient(fetchFn));
    await controller.load();
    render(CardDAVConflicts, { controller });

    await fireEvent.click(screen.getByRole('button', { name: 'Review conflict 41 in Synthetic contacts' }));
    await screen.findByRole('button', { name: 'Use address book version' });
    await fireEvent.click(screen.getByRole('button', { name: 'Use address book version' }));
    await fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Use address book version' }));

    await waitFor(() => expect(screen.queryByRole('button', { name: 'Review conflict 41 in Synthetic contacts' })).toBeNull());
    const next = screen.getByRole('button', { name: 'Review conflict 42 in Synthetic contacts' });
    await waitFor(() => expect(document.activeElement).toBe(next));
    expect(screen.getAllByRole('status')).toHaveLength(1);
    expect(screen.getByRole('status').textContent).toBe('Contact conflict resolved using the address book version.');
    expect(posts).toBe(1);
    controller.destroy();
  });

  it('focuses the stable queue heading when the resolved row has no connected neighbor', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (request.method === 'POST') {
        return Response.json({ id: 41, status: 'resolved', resolution: 'keep_remote' });
      }
      if (path.endsWith('/41')) return Response.json(conflictDetail(41));
      return Response.json({ conflicts: [listItem(41)] });
    });
    const controller = new CardDAVConflictsController(createAPIClient(fetchFn));
    await controller.load();
    render(CardDAVConflicts, { controller });

    await fireEvent.click(screen.getByRole('button', { name: 'Review conflict 41 in Synthetic contacts' }));
    await fireEvent.click(await screen.findByRole('button', { name: 'Use address book version' }));
    await fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Use address book version' }));

    const heading = screen.getByRole('heading', { name: 'Unresolved conflicts' });
    await waitFor(() => expect(document.activeElement).toBe(heading));
    expect(screen.getByText('No contact conflicts.')).toBeDefined();
    controller.destroy();
  });

  it('closes stale intent, locks actions after failed reconciliation, and retries GETs only', async () => {
    let posts = 0;
    let listReads = 0;
    let detailReads = 0;
    let failReads = true;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (request.method === 'POST') {
        posts += 1;
        return Response.json({ error: 'carddav_conflict_stale' }, { status: 409 });
      }
      if (path === '/api/v1/carddav/conflicts') {
        listReads += 1;
        if (listReads > 1 && failReads) return Response.json({ error: 'unavailable' }, { status: 503 });
        return Response.json({ conflicts: [listItem(41)] });
      }
      detailReads += 1;
      if (detailReads > 1 && failReads) return Response.json({ error: 'unavailable' }, { status: 503 });
      return Response.json(conflictDetail(41, { allowed_resolutions: ['keep_local'] }));
    });
    const controller = new CardDAVConflictsController(createAPIClient(fetchFn));
    await controller.load();
    render(CardDAVConflicts, { controller });
    await fireEvent.click(screen.getByRole('button', { name: 'Review conflict 41 in Synthetic contacts' }));
    await screen.findByRole('button', { name: 'Use msgvault version' });
    await fireEvent.click(screen.getByRole('button', { name: 'Use msgvault version' }));
    await fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Delete from address book' }));

    expect(await screen.findByText('Unable to confirm whether your choice was saved. Refresh before choosing again.')).toBeDefined();
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(screen.queryByRole('button', { name: 'Use msgvault version' })).toBeNull();
    expect(posts).toBe(1);

    failReads = false;
    await fireEvent.click(screen.getByRole('button', { name: 'Refresh contact' }));
    expect(await screen.findByRole('button', { name: 'Use msgvault version' })).toBeDefined();
    expect([posts, listReads, detailReads]).toEqual([1, 3, 3]);
    controller.destroy();
  });

  it('aborts a pending resolution and prevents late focus after the Settings CardDAV context is destroyed', async () => {
    const mutation = deferredResponse();
    let mutationSignal: AbortSignal | undefined;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (request.method === 'POST') {
        mutationSignal = request.signal;
        return mutation.promise;
      }
      if (path === '/api/v1/carddav/connections') return Response.json({ connections: [] });
      if (path === '/api/v1/carddav/status') return Response.json({ configured: true, available: true, credential_configured: true, enabled: false, scheduled: false, schedule: '' });
      if (path === '/api/v1/carddav/books') return Response.json({ books: [] });
      if (path === '/api/v1/carddav/runs') return Response.json({ runs: [] });
      if (path.endsWith('/41')) return Response.json(conflictDetail(41));
      if (path === '/api/v1/carddav/conflicts') return Response.json({ conflicts: [listItem(41)] });
      throw new Error(`Unexpected ${request.method} ${path}`);
    });
    const focus = vi.spyOn(HTMLElement.prototype, 'focus');
    const rendered = render(CardDAVSettingsWorkspace, { client: createAPIClient(fetchFn), settings: [] });
    await fireEvent.click(await screen.findByRole('button', { name: 'Review conflict 41 in Synthetic contacts' }));
    await fireEvent.click(await screen.findByRole('button', { name: 'Use address book version' }));
    await fireEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Use address book version' }));
    await waitFor(() => expect(mutationSignal).toBeDefined());

    rendered.unmount();
    const focusCallsAfterDestroy = focus.mock.calls.length;
    expect(mutationSignal?.aborted).toBe(true);
    mutation.resolve(Response.json({ id: 41, status: 'resolved', resolution: 'keep_remote' }));
    await Promise.resolve();

    expect(focus).toHaveBeenCalledTimes(focusCallsAfterDestroy);
    expect(document.body.textContent).not.toContain('Contact conflict resolved');
  });

  it('warns about unsaved card details on keep_local deletion, pins review_revision, and refreshes on 409', async () => {
    let detailReads = 0;
    const bodies: Array<Record<string, unknown>> = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = requestOf(input);
      const path = new URL(request.url).pathname;
      if (request.method === 'POST') {
        const body = await request.json() as Record<string, unknown>;
        bodies.push(body);
        if (body.expected_review_revision === 3) {
          return Response.json({
            error: 'carddav_unsaved_card_details',
            message: 'The synced card changed. Review the details that will be deleted and confirm again.'
          }, { status: 409 });
        }
        return Response.json({ id: 41, status: 'resolved', resolution: 'keep_local' });
      }
      if (path.endsWith('/41')) {
        detailReads += 1;
        return Response.json(conflictDetail(41, {
          local: contactSummary('deleted'),
          remote: contactSummary('present', { display_name: 'Remote Contact' }),
          allowed_resolutions: ['keep_local', 'keep_remote'],
          review_revision: detailReads === 1 ? 3 : 4,
          unsaved_card_details: detailReads === 1 ? ['birthday', 'note'] : ['birthday', 'note', 'photo']
        }));
      }
      return Response.json({ conflicts: [listItem(41, { local_state: 'deleted', remote_state: 'present' })] });
    });
    const controller = new CardDAVConflictsController(createAPIClient(fetchFn));
    await controller.load();
    render(CardDAVConflicts, { controller });

    await fireEvent.click(screen.getByRole('button', { name: 'Review conflict 41 in Synthetic contacts' }));
    await fireEvent.click(await screen.findByRole('button', { name: 'Use msgvault version' }));

    const dialog = screen.getByRole('dialog', { name: 'Delete from address book' });
    expect(dialog.textContent).toContain('birthday and note');
    expect(dialog.textContent).toContain('Publishing again will not restore them.');

    await fireEvent.click(within(dialog).getByRole('button', { name: 'Delete from address book' }));

    let confirmAgain!: HTMLElement;
    await waitFor(() => {
      const refreshedDialog = screen.getByRole('dialog', { name: 'Delete from address book' });
      expect(refreshedDialog.textContent).toContain('birthday, note, and photo');
      expect(refreshedDialog.textContent).toContain('The synced card changed.');
      confirmAgain = within(refreshedDialog).getByRole('button', { name: 'Delete from address book' });
    });

    await fireEvent.click(confirmAgain);

    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(bodies).toEqual([
      { choice: 'keep_local', expected_review_revision: 3, discard_unsaved_details: true },
      { choice: 'keep_local', expected_review_revision: 4, discard_unsaved_details: true }
    ]);
    controller.destroy();
  });
});

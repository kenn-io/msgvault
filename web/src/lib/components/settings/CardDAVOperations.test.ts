import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { describe, expect, it, vi } from 'vitest';

import { createAPIClient } from '../../api/client';
import { CardDAVController } from '../../carddav/controller.svelte';
import CardDAVOperations from './CardDAVOperations.svelte';

const conflictWarning = /as of the last manual sync/;

function warningText(): string | undefined {
  return screen.queryByText(conflictWarning)?.textContent?.replace(/\s+/g, ' ').trim();
}

const conflictResult = {
  cards_scanned: 4, participants_bound: 0, participants_unbound: 0, conflicts: 2,
  conflict_details: [
    { participant_id: 11, person_ids: [3, 7], reason: 'shared_address' },
    { participant_id: 12, person_ids: [4, 7], reason: 'existing_person' },
  ],
};

describe('CardDAVOperations', () => {
  it('opens normalized CardDAV operation history through its shell callback', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL((input instanceof Request ? input : new Request(input)).url).pathname;
      if (path.endsWith('/status')) return Response.json({ configured: false, available: false, credential_configured: false, enabled: false, scheduled: false, schedule: '' });
      if (path.endsWith('/books')) return Response.json({ books: [] });
      return Response.json({ runs: [] });
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    const onOpenOperations = vi.fn();
    render(CardDAVOperations, { controller, onOpenOperations });

    await fireEvent.click(screen.getByRole('button', { name: 'View CardDAV operations' }));

    expect(onOpenOperations).toHaveBeenCalledOnce();
    controller.destroy();
  });

  it('shows queue time while a sync is admitted and running', async () => {
    const controller = new CardDAVController(createAPIClient(vi.fn<typeof fetch>()));
    const status = {
      configured: true, available: true, credential_configured: true, enabled: true,
      scheduled: true, schedule: '0 * * * *', scheduler_running: false, queued_at: '2026-10-01T15:04:00Z'
    };
    controller.status = status;
    controller.statusLoading = false;
    render(CardDAVOperations, { controller });
    const queued = screen.getByText('Queued since', { exact: false });
    expect(queued.querySelector('time')?.getAttribute('datetime')).toBe('2026-10-01T15:04:00Z');
    controller.status = { ...status, scheduler_running: true };
    await waitFor(() => expect(screen.getByLabelText('Active CardDAV sync').textContent).toContain('Running'));
    controller.status = { ...status, active: {
      id: 1, account_id: 1, trigger: 'scheduled', full: false, state: 'running', started_at: '2026-10-01T15:05:00Z', books: 0, created: 0, updated: 0, removed: 0
    } };
    await waitFor(() => expect(screen.getByText('Started', { exact: false }).getAttribute('datetime')).toBe('2026-10-01T15:05:00Z'));
    expect(screen.getByText('Queued since', { exact: false })).toBeDefined();
    controller.destroy();
  });

  it('renders independent status, roles, history and never exposes a book URL marker', async () => {
    const forbidden = 'forbidden-url-marker.example.test/private';
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/status')) return Response.json({
        configured: true, available: true, credential_configured: true, enabled: false,
        scheduled: false, schedule: '', latest: {
          id: 4, trigger: 'manual', full: false, state: 'partial', started_at: '2026-08-28T10:00:00Z',
          finished_at: '2026-08-28T10:01:00Z', books: 2, created: 1, updated: 3, removed: 1,
          error_code: 'sync_failed', error_message: 'Some contacts need attention.'
        }
      });
      if (path.endsWith('/books')) return Response.json({ books: [{
        id: 7, name: 'Personal', url: `https://${forbidden}`, subscribed: true,
        lookup_source: false, write_target: false, needs_full_reconcile: true
      }] });
      if (path.endsWith('/runs')) return Response.json({ runs: [] });
      throw new Error(`Unexpected ${request.method} ${path}`);
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    const rendered = render(CardDAVOperations, { controller });

    expect(screen.getByText('Configured')).toBeDefined();
    expect(screen.getByText('Runtime available')).toBeDefined();
    expect(screen.getByText('Manual sync only')).toBeDefined();
    expect(screen.getByText('Partial')).toBeDefined();
    expect(screen.getByText('2 books · 1 created · 3 updated · 1 removed')).toBeDefined();
    expect(screen.getByText('Address book will be rechecked on next sync')).toBeDefined();
    expect(screen.getByText('No CardDAV sync history yet.')).toBeDefined();
    expect(rendered.container.textContent).not.toContain(forbidden);
    expect(rendered.container.innerHTML).not.toContain(forbidden);
    expect((screen.getByRole('button', { name: 'Sync now' }) as HTMLButtonElement).disabled).toBe(false);
    controller.destroy();
  });

  it('enforces publish-implies-sync in the visible draft and applies the exact row intent', async () => {
    const requests: Request[] = [];
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/status')) return Response.json({ configured: true, available: true, credential_configured: true, enabled: true, scheduled: true, schedule: '0 2 * * *' });
      if (request.method === 'GET' && path.endsWith('/books')) return Response.json({ books: [{ id: 7, name: 'Personal', url: 'https://forbidden.example.test', subscribed: false, lookup_source: false, write_target: false, needs_full_reconcile: false }] });
      if (path.endsWith('/runs')) return Response.json({ runs: [] });
      if (request.method === 'PATCH') return Response.json({ id: 7, name: 'Personal', url: 'https://forbidden.example.test', subscribed: true, lookup_source: false, write_target: true, needs_full_reconcile: false });
      throw new Error(`Unexpected ${request.method} ${path}`);
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    render(CardDAVOperations, { controller });

    expect(screen.getByText(/one write target across all CardDAV connections/)).toBeDefined();
    expect(screen.getByText(/clears the previous write target, including a book on another connection/)).toBeDefined();
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Publish here for Personal' }));
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Publish everyone on sync to Personal' }));
    expect(screen.getByText(/including Private Notes/)).toBeDefined();
    expect(screen.getByText('Publishing here also enables contact sync for this book.')).toBeDefined();
    expect((screen.getByRole('checkbox', { name: 'Sync contacts for Personal' }) as HTMLInputElement).checked).toBe(true);
    await fireEvent.click(screen.getByRole('button', { name: 'Apply roles for Personal' }));
    await waitFor(() => expect(requests.some((request) => request.method === 'PATCH')).toBe(true));
    const patch = requests.find((request) => request.method === 'PATCH')!;
    await expect(patch.clone().json()).resolves.toEqual({ subscribed: true, lookup_source: false, write_target: true, publish_policy: 'all' });
    controller.destroy();
  });

  it('shows the saved publish policy again after Publish here is switched off and on', async () => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL((input instanceof Request ? input : new Request(input)).url).pathname;
      if (path.endsWith('/status')) return Response.json({ configured: true, available: true, credential_configured: true, enabled: false, scheduled: false, schedule: '' });
      if (path.endsWith('/books')) return Response.json({ books: [{ id: 7, name: 'Personal', url: 'https://forbidden.example.test', subscribed: true, lookup_source: false, write_target: true, publish_policy: 'all', needs_full_reconcile: false }] });
      return Response.json({ runs: [] });
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    render(CardDAVOperations, { controller });

    await fireEvent.click(screen.getByRole('checkbox', { name: 'Publish here for Personal' }));
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Publish here for Personal' }));

    expect((screen.getByRole('checkbox', { name: 'Publish everyone on sync to Personal' }) as HTMLInputElement).checked).toBe(true);
    controller.destroy();
  });

  it('leaves an untouched publish policy out when another role is changed', async () => {
    const requests: Request[] = [];
    const personal = { id: 7, name: 'Personal', url: 'https://forbidden.example.test', subscribed: true, lookup_source: false, write_target: true, publish_policy: 'all', needs_full_reconcile: false };
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      requests.push(request);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/status')) return Response.json({ configured: true, available: true, credential_configured: true, enabled: false, scheduled: false, schedule: '' });
      if (request.method === 'GET' && path.endsWith('/books')) return Response.json({ books: [personal] });
      if (request.method === 'PATCH') return Response.json({ ...personal, lookup_source: true, publish_policy: 'manual' });
      return Response.json({ runs: [] });
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    render(CardDAVOperations, { controller });

    await fireEvent.click(screen.getByRole('checkbox', { name: 'Use for lookup for Personal' }));
    expect((screen.getByRole('checkbox', { name: 'Publish everyone on sync to Personal' }) as HTMLInputElement).checked).toBe(true);
    await fireEvent.click(screen.getByRole('button', { name: 'Apply roles for Personal' }));
    await waitFor(() => expect(requests.some((request) => request.method === 'PATCH')).toBe(true));
    const patch = requests.find((request) => request.method === 'PATCH')!;
    await expect(patch.clone().json()).resolves.toEqual({ subscribed: true, lookup_source: true, write_target: true });
    controller.destroy();
  });

  it.each([
    { reason: 'credential_missing', available: false, message: 'No CardDAV credential is stored. Connect the account in CardDAV settings and save it.' },
    { reason: 'google_authorization_required', available: true, message: 'Check the selected OAuth app\'s client settings. Connect Google in CardDAV account settings, or run msgvault carddav authorize-google with your account email and OAuth app, then try again.' },
    { reason: 'microsoft_authorization_required', available: true, message: 'Microsoft Contacts authorization is required. Sign in with Microsoft in CardDAV account settings, then test the connection.' },
  ])('shows repair instructions for $reason and keeps sync disabled', async ({ reason, available, message }) => {
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const path = new URL((input instanceof Request ? input : new Request(input)).url).pathname;
      if (path.endsWith('/status')) return Response.json({ configured: true, available, credential_configured: false, enabled: true, scheduled: false, schedule: '', repair_reason: reason });
      if (path.endsWith('/books')) return Response.json({ books: [] });
      return Response.json({ runs: [] });
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    render(CardDAVOperations, { controller });

    expect(screen.getByRole('alert').textContent).toContain(message);
    expect((screen.getByRole('button', { name: 'Sync now' }) as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByText('No discovered address books.')).toBeDefined();
    controller.destroy();
  });

  it('keeps retained books read-only until status confirms runtime readiness', async () => {
    let statusReads = 0;
    const fetchFn = vi.fn<typeof fetch>(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/status')) {
        if (statusReads++ === 0) return Response.json({ configured: true, available: true, credential_configured: true, enabled: false, scheduled: false, schedule: '' });
        return Response.json({ error: 'unavailable', message: 'unsafe status detail' }, { status: 503 });
      }
      if (path.endsWith('/books')) {
        return Response.json({ books: [{
          id: 8, name: 'Retained book', url: 'https://forbidden.example.test', subscribed: true,
          lookup_source: false, write_target: false, needs_full_reconcile: false
        }] });
      }
      return Response.json({ runs: [{
        id: 5, trigger: 'scheduled', full: false, state: 'succeeded',
        started_at: '2026-08-28T09:00:00Z', finished_at: '2026-08-28T09:01:00Z',
        books: 1, created: 1, updated: 0, removed: 0
      }] });
    });
    const controller = new CardDAVController(createAPIClient(fetchFn));
    await controller.load();
    await controller.retryStatus();
    render(CardDAVOperations, { controller });

    expect((screen.getByRole('button', { name: 'Retry CardDAV status' }) as HTMLButtonElement).disabled).toBe(false);
    expect(screen.getByText('1 books · 1 created · 0 updated · 0 removed')).toBeDefined();
    for (const control of screen.getAllByRole('checkbox')) {
      expect((control as HTMLInputElement).disabled).toBe(true);
    }
    expect((screen.getByRole('button', { name: 'Apply roles for Retained book' }) as HTMLButtonElement).disabled).toBe(true);
    controller.destroy();
  });

  it('labels history from the API connection rather than the account ID', async () => {
    const client = createAPIClient(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/status')) return Response.json({
        configured: false, available: false, credential_configured: false,
        enabled: false, scheduled: false, schedule: ''
      });
      if (path.endsWith('/runs')) return Response.json({ runs: [
        { id: 3, account_id: 1, connection: 'work' },
        { id: 2, account_id: 7, connection: 'default' },
        { id: 1, account_id: 1 }
      ].map(run => ({
        ...run, trigger: 'manual', full: false, state: 'succeeded',
        started_at: '2026-08-28T09:00:00Z', books: 1, created: 0, updated: 0, removed: 0
      })) });
      throw new Error(`Unexpected ${request.method} ${path}`);
    });
    const controller = new CardDAVController(client);
    await controller.load();
    render(CardDAVOperations, { controller });

    expect(screen.getAllByRole('row').slice(1).map(row => row.querySelector('td')?.textContent)).toEqual([
      'work', 'default', 'Unknown connection'
    ]);
    controller.destroy();
  });

  it('shows binding conflicts and the review command in scheduled run history', async () => {
    const client = createAPIClient(async (input) => {
      const request = input instanceof Request ? input : new Request(input);
      const path = new URL(request.url).pathname;
      if (path.endsWith('/status')) return Response.json({
        configured: false, available: false, credential_configured: false,
        enabled: false, scheduled: false, schedule: ''
      });
      if (path.endsWith('/runs')) return Response.json({ runs: [{
        id: 3, account_id: 1, trigger: 'scheduled', full: false, state: 'succeeded',
        started_at: '2026-08-28T09:00:00Z', finished_at: '2026-08-28T09:01:00Z',
        books: 1, created: 0, updated: 1, removed: 0, binding_conflicts: 2
      }, {
        id: 2, account_id: 1, trigger: 'scheduled', full: false, state: 'succeeded',
        started_at: '2026-08-27T09:00:00Z', finished_at: '2026-08-27T09:01:00Z', books: 1, created: 0, updated: 0, removed: 0, binding_conflicts: 1
      }] });
      if (path.endsWith('/books')) return Response.json({ books: [] });
      throw new Error(`Unexpected ${request.method} ${path}`);
    });
    const controller = new CardDAVController(client);
    await controller.load();
    render(CardDAVOperations, { controller });

    const rows = screen.getAllByRole('row');
    expect(rows[1].textContent).toContain('2 binding conflicts archive‑wide as of this run');
    expect(rows[2].textContent).toContain('1 binding conflict archive‑wide as of this run');
    expect(screen.getAllByText('msgvault carddav bind-participants --dry-run')).toHaveLength(1);
    controller.destroy();
  });

  it('calls Sync now with the selected connection', async () => {
    const controller = new CardDAVController(createAPIClient(async input => {
      const path = new URL((input as Request).url).pathname;
      if (path.endsWith('/status')) return Response.json({ configured: true, available: true, credential_configured: true, enabled: true, scheduled: false, schedule: '' });
      if (path.endsWith('/books')) return Response.json({ books: [] });
      return Response.json({ runs: [] });
    }));
    await controller.load();
    const sync = vi.spyOn(controller, 'sync').mockResolvedValue(undefined);
    render(CardDAVOperations, { controller, syncConnection: 'work' });
    await fireEvent.click(screen.getByRole('button', { name: 'Sync now' }));
    expect(sync).toHaveBeenCalledExactlyOnceWith('work');
    controller.destroy();
  });

  it.each([
    { name: 'one', count: 1, warning: '1 CardDAV binding conflict archive‑wide as of the last manual sync.' },
    { name: 'zero', count: 0, warning: undefined },
    { name: 'absent', count: undefined, warning: undefined },
  ])('shows the binding conflict warning only for a positive count: $name', ({ count, warning }) => {
    const controller = new CardDAVController(createAPIClient(vi.fn<typeof fetch>()));
    controller.bindingConflicts = count;
    render(CardDAVOperations, { controller });

    expect(warningText()).toBe(warning);
    expect(screen.queryByRole('button', { name: 'Show conflicts' }) !== null).toBe(warning !== undefined);
    controller.destroy();
  });

  it('lists binding conflicts from the warning with a dry run, retries a failed load, and hides the list', async () => {
    const bodies: unknown[] = [];
    let response: 'fail' | 'none' | 'conflicts' = 'fail';
    const controller = new CardDAVController(createAPIClient(async (input) => {
      const request = input as Request;
      const path = new URL(request.url).pathname;
      if (path.endsWith('/participant-bindings')) {
        bodies.push(await request.json());
        if (response === 'fail') return Response.json({ error: 'carddav_binding_failed', message: 'failed' }, { status: 500 });
        if (response === 'none') return Response.json({ ...conflictResult, conflicts: 0, conflict_details: [] });
        // A daemon restarted onto a newer build can send a reason this page predates.
        return Response.json({ ...conflictResult, conflict_details: [...conflictResult.conflict_details, { participant_id: 15, person_ids: [6, 8], reason: 'newer_reason' }] });
      }
      throw new Error(`Unexpected ${request.method} ${path}`);
    }));
    controller.bindingConflicts = 2;
    render(CardDAVOperations, { controller });

    await fireEvent.click(screen.getByRole('button', { name: 'Show conflicts' }));
    expect(await screen.findByText('Unable to load CardDAV binding conflicts.')).toBeDefined();
    response = 'none';
    await fireEvent.click(screen.getByRole('button', { name: 'Retry binding conflicts' }));
    expect(await screen.findByText('No binding conflicts remain.')).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Hide conflicts' }));
    expect(screen.queryByText('No binding conflicts remain.')).toBeNull();
    response = 'conflicts';
    await fireEvent.click(screen.getByRole('button', { name: 'Show conflicts' }));
    expect(await screen.findByText('Participant 11: address shared by multiple people, people 3, 7')).toBeDefined();
    expect(screen.getByText('Participant 12: participant already belongs to another person, people 4, 7')).toBeDefined();
    expect(screen.getByText('Participant 15: conflicting participant ownership, people 6, 8')).toBeDefined();
    expect(bodies).toEqual([{ dry_run: true, undo: false }, { dry_run: true, undo: false }, { dry_run: true, undo: false }]);
    controller.destroy();
  });
});

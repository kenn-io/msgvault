import { tick } from 'svelte';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { createAPIClient } from '../../api/client';
import { DeletionsController } from '../../deletions/controller.svelte';
import { batch } from '../../deletions/fixtures.test-support';
import DeletionsWorkspace from './DeletionsWorkspace.svelte';

function detail(id: string, status: string, overrides: Record<string, unknown> = {}) {
  return {
    ...batch(id, status, 2), account: 'archive@example.com',
    summary: {
      accounts: ['archive@example.com'], date_range: ['2026-07-01T00:00:00Z', '2026-07-09T00:00:00Z'],
      message_count: 2, total_size_bytes: 4096, top_senders: [{ sender: 'news@example.com', count: 2 }]
    },
    ...overrides
  };
}

interface Seen { method: string; path: string }

function api(batches: unknown[], seen: Seen[] = []) {
  return createAPIClient(vi.fn<typeof fetch>(async (input) => {
    const request = input instanceof Request ? input : new Request(input);
    const path = new URL(request.url).pathname;
    seen.push({ method: request.method, path });
    if (path === '/api/v1/deletions') return Response.json({ manifests: batches });
    const id = path.split('/').at(-1)!;
    return Response.json(detail(id, 'pending'));
  }));
}

afterEach(() => {
  vi.useRealTimers();
  document.body.replaceChildren();
});

describe('DeletionsWorkspace', () => {
  it.each([
    ['an HTTP error', async () => Response.json({ message: 'Offline' }, { status: 500 }), 'Error code: 500'],
    ['a network failure', async () => { throw new TypeError('Failed to fetch'); }, 'Error code: network'],
  ])('shows the full-pane load error with its code and retries when the first list load fails with %s', async (_name, fail, code) => {
    let lists = 0;
    const client = createAPIClient(async () => ++lists === 1 ? fail() : Response.json({ manifests: [batch('b1', 'pending', 2)] }));
    const controller = new DeletionsController(client);
    const view = render(DeletionsWorkspace, { client, controller });
    try {
      expect(await screen.findByText("Can't load staged deletions")).toBeDefined();
      expect(screen.getByText(new RegExp(code))).toBeDefined();
      expect(screen.queryByText('Nothing staged')).toBeNull();
      await fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
      expect(await screen.findByRole('table', { name: 'Staged deletions' })).toBeDefined();
      expect(lists).toBe(2);
    } finally { view.unmount(); controller.destroy(); }
  });

  it('keeps the table and shows a retry notice when a refresh fails', async () => {
    let lists = 0;
    const client = createAPIClient(async () => ++lists === 2
      ? Response.json({ message: 'Down' }, { status: 503 })
      : Response.json({ manifests: [batch('b1', 'pending', 2)] }));
    const controller = new DeletionsController(client);
    const view = render(DeletionsWorkspace, { client, controller });
    try {
      await screen.findByRole('table', { name: 'Staged deletions' });
      await controller.refresh();
      const alert = await screen.findByRole('alert');
      expect(within(alert).getByText("Can't load staged deletions.")).toBeDefined();
      expect(screen.getByRole('table', { name: 'Staged deletions' })).toBeDefined();
      await fireEvent.click(within(alert).getByRole('button', { name: 'Retry' }));
      await waitFor(() => expect(screen.queryByRole('alert')).toBeNull());
      expect(lists).toBe(3);
    } finally { view.unmount(); controller.destroy(); }
  });

  it('lists staged batches and shows cancelled history without detail reads', async () => {
    const seen: Seen[] = [];
    const client = api([
      { ...batch('b1', 'pending', 2), account: 'work@example.com' },
      { ...batch('hidden', 'cancelled', 3), account: 'personal@example.com' },
    ], seen);
    render(DeletionsWorkspace, { client, controller: new DeletionsController(client) });
    expect(await screen.findByRole('cell', { name: '2' })).toBeDefined();
    expect(screen.getByText('Staged')).toBeDefined();
    expect(screen.queryByText('b1')).toBeNull();
    expect(screen.getByRole('button', { name: 'Copy command: msgvault delete-staged' })).toBeDefined();
    expect(screen.queryByText(/manifest/i)).toBeNull();
    expect(screen.getAllByRole('button', { name: /^Open batch from/ })).toHaveLength(1);
    expect(screen.queryByRole('cell', { name: '3' })).toBeNull();
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Show cancelled (1)' }));
    expect(screen.getByRole('cell', { name: '3' })).toBeDefined();
    expect(screen.getByText('Cancelled')).toBeDefined();
    expect(screen.getAllByRole('button', { name: /^Open batch from/ })).toHaveLength(2);
    const table = screen.getByRole('table', { name: 'Staged deletions' });
    const rows = within(table).getAllByRole('row').slice(1);
    expect(within(rows[0]).getByText('work@example.com')).toBeDefined();
    expect(within(rows[1]).getByText('personal@example.com')).toBeDefined();
    expect(seen).toEqual([{ method: 'GET', path: '/api/v1/deletions' }]);
  });

  it('shows a detail error in the panel and retries to show the account and counts', async () => {
    let reads = 0;
    const client = createAPIClient(async input => {
      const request = input as Request;
      if (request.url.endsWith('/deletions')) return Response.json({ manifests: [batch('b1', 'pending', 2)] });
      if (request.url.endsWith('/deletions/b1')) return ++reads === 1
        ? Response.json({}, { status: 503 })
        : Response.json(detail('b1', 'failed', { execution: { succeeded: 1, failed: 1, failed_ids: ['message-a'] } }));
      throw new Error(`Unexpected request: ${request.url}`);
    });
    const controller = new DeletionsController(client);
    const view = render(DeletionsWorkspace, { client, controller });
    try {
      await fireEvent.click(await screen.findByRole('button', { name: /^Open batch from/ }));
      const panel = screen.getByRole('dialog', { name: /^Staged / });
      const alert = await within(panel).findByRole('alert');
      expect(within(alert).getByText("Can't load batch details.")).toBeDefined();
      expect(within(panel).queryByText('Account unavailable')).toBeNull();
      expect(within(panel).getByText('Staged')).toBeDefined();
      expect(within(panel).getByRole('button', { name: 'Cancel batch' })).toBeDefined();
      await fireEvent.click(within(alert).getByRole('button', { name: 'Retry' }));
      expect(await within(panel).findByText('archive@example.com')).toBeDefined();
      expect(within(panel).getByText('1 deleted · 1 failed')).toBeDefined();
      expect(within(panel).getByText('message-a')).toBeDefined();
      expect(within(panel).queryByRole('alert')).toBeNull();
      expect(reads).toBe(2);
    } finally { view.unmount(); controller.destroy(); }
  });

  it('shows Account unavailable after loading batch details without an account', async () => {
    const seen: Seen[] = [];
    let finish!: (response: Response) => void;
    const client = createAPIClient(async input => {
      const request = input as Request;
      const path = new URL(request.url).pathname;
      seen.push({ method: request.method, path });
      if (path.endsWith('/deletions')) return Response.json({ manifests: [batch('b1', 'pending', 2)] });
      return new Promise(resolve => { finish = resolve; });
    });
    render(DeletionsWorkspace, { client, controller: new DeletionsController(client) });
    await fireEvent.click(await screen.findByRole('button', { name: /^Open batch from/ }));
    const panel = screen.getByRole('dialog', { name: /^Staged / });
    expect(within(panel).queryByText('Account unavailable')).toBeNull();
    expect(within(panel).getByText('Loading…')).toBeDefined();
    const { account, ...withoutAccount } = detail('b1', 'completed');
    finish(Response.json(withoutAccount));
    expect(await within(panel).findByText('Account unavailable')).toBeDefined();
    expect(within(panel).queryByText('Loading…')).toBeNull();
    expect(seen).toEqual([{ method: 'GET', path: '/api/v1/deletions' }, { method: 'GET', path: '/api/v1/deletions/b1' }]);
  });

  it('keeps the batch and confirmation after failed cancellation, then retries', async () => {
    let deletes = 0;
    const onChanged = vi.fn();
    const client = createAPIClient(async input => {
      const request = input as Request;
      if (request.url.endsWith('/deletions')) return Response.json({ manifests: [batch('b1', 'in_progress', 2)] });
      if (request.method === 'DELETE') return ++deletes === 1 ? Response.json({ message: 'Busy' }, { status: 500 }) : Response.json({ id: 'b1', status: 'cancelled' });
      return Response.json(detail('b1', deletes >= 2 ? 'cancelled' : 'in_progress'));
    });
    render(DeletionsWorkspace, { client, controller: new DeletionsController(client), onChanged });
    await fireEvent.click(await screen.findByRole('button', { name: /^Open batch from/ }));
    await fireEvent.click(await screen.findByRole('button', { name: 'Cancel batch' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Keep staged' }));
    expect(deletes).toBe(0);
    await fireEvent.click(screen.getByRole('button', { name: 'Cancel batch' }));
    let dialog = screen.getByRole('dialog', { name: 'Cancel deletion batch?' });
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel batch' }));
    await within(dialog).findByText('Busy');
    expect(onChanged).not.toHaveBeenCalled();
    expect(screen.getAllByRole('alert')).toEqual([within(dialog).getByRole('alert')]);
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Keep staged' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Cancel batch' }));
    expect(screen.queryByText('Busy')).toBeNull();
    dialog = screen.getByRole('dialog', { name: 'Cancel deletion batch?' });
    await fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel batch' }));
    await waitFor(() => expect(onChanged).toHaveBeenCalledOnce());
    const panel = screen.getByRole('dialog', { name: /^Staged / });
    expect(within(panel).getByText('Cancelled')).toBeDefined();
    expect(within(panel).queryByRole('button', { name: 'Cancel batch' })).toBeNull();
  });
});

it('keeps the selected batch when another batch-detail lookup finishes late', async () => {
  let finish!: (response: Response) => void;
  const client = createAPIClient(async input => {
    const request = input as Request;
    if (request.url.endsWith('/deletions')) return Response.json({ manifests: [batch('a', 'pending', 2), batch('b', 'pending', 3)] });
    return request.url.endsWith('/a') ? new Promise(resolve => { finish = resolve; }) : Response.json(detail('b', 'pending', { description: 'Batch B review' }));
  });
  const controller = new DeletionsController(client);
  render(DeletionsWorkspace, { client, controller });
  const rows = await screen.findAllByRole('button', { name: /^Open batch from/ });
  await fireEvent.click(rows[0]);
  await fireEvent.click(rows[1]);
  await screen.findByText('Batch B review');
  const response = Response.json({}, { status: 500 });
  const readBody = vi.spyOn(response, 'text');
  finish(response);
  await waitFor(() => expect(readBody).toHaveResolvedWith('{}'));
  await tick();
  expect(screen.getByText('Batch B review')).toBeDefined();
});

it.each([
  ['Partly failed', 4, 2, 'kit-chip--tone-warning'],
  ['Failed', 0, 6, 'kit-chip--tone-danger'],
])('shows a batch as "%s" in the list and panel and offers cancellation', async (label, succeeded, failed, tone) => {
  const client = createAPIClient(async input => (input as Request).url.endsWith('/deletions')
    ? Response.json({ manifests: [{ ...batch('terminal', 'failed', 6), succeeded }] })
    : Response.json(detail('terminal', 'failed', { execution: { failed_ids: ['message-a', 'message-b'], succeeded, failed } })));
  render(DeletionsWorkspace, { client, controller: new DeletionsController(client) });
  await fireEvent.click(await screen.findByRole('button', { name: /^Open batch from/ }));
  const panel = screen.getByRole('dialog', { name: /^Staged / });
  await within(panel).findByText(`${succeeded} deleted · ${failed} failed`);
  const table = screen.getByRole('table', { name: 'Staged deletions' });
  for (const region of [table, panel]) {
    expect(within(region).getByText(label).closest('.kit-chip')!.className).toContain(tone);
  }
  expect(within(panel).getByText('message-a')).toBeDefined();
  expect(within(panel).getByText('message-b')).toBeDefined();
  expect(within(panel).getByRole('button', { name: 'Cancel batch' })).toBeDefined();
});

it.each([
  ['failed', 4, 'Cancel deletion of the remaining 2 messages? Messages already deleted stay deleted.'],
  ['failed', 0, 'Cancel deletion of 6 messages from the source?'],
  ['pending', undefined, 'Cancel deletion of 6 messages from the source?'],
  ['in_progress', undefined, 'Cancel deletion of the remaining messages? Messages already deleted stay deleted.'],
])('describes the scope of cancelling a batch (%s, %s deleted)', async (status, succeeded, text) => {
  const client = createAPIClient(async input => (input as Request).url.endsWith('/deletions')
    ? Response.json({ manifests: [{ ...batch('b1', status, 6), succeeded }] })
    : Response.json(detail('b1', status)));
  const controller = new DeletionsController(client);
  const view = render(DeletionsWorkspace, { client, controller });
  try {
    await fireEvent.click(await screen.findByRole('button', { name: /^Open batch from/ }));
    await fireEvent.click(screen.getByRole('button', { name: 'Cancel batch' }));
    const dialog = screen.getByRole('dialog', { name: 'Cancel deletion batch?' });
    expect(within(dialog).getByText(/^Cancel deletion of/).textContent).toBe(text);
  } finally { view.unmount(); controller.destroy(); }
});

it('rereads the open panel when only the listed success count changes', async () => {
  let succeeded = 4;
  const client = createAPIClient(async input => (input as Request).url.endsWith('/deletions')
    ? Response.json({ manifests: [{ ...batch('retry', 'failed', 6), succeeded }] })
    : Response.json(detail('retry', 'failed', { execution: { succeeded, failed: 6 - succeeded } })));
  const controller = new DeletionsController(client);
  const view = render(DeletionsWorkspace, { client, controller });
  try {
    await fireEvent.click(await screen.findByRole('button', { name: /^Open batch from/ }));
    await screen.findByText('4 deleted · 2 failed');
    succeeded = 5;
    await controller.refresh();
    expect(await screen.findByText('5 deleted · 1 failed')).toBeDefined();
  } finally { view.unmount(); controller.destroy(); }
});

it('keeps the table and open detail visible during background list reads', async () => {
  let lists = 0, finish: (response: Response) => void;
  const client = createAPIClient(async input => {
    if ((input as Request).url.endsWith('/deletions')) {
      if (++lists === 1) return Response.json({ manifests: [batch('b1', 'pending')] });
      return new Promise(resolve => finish = resolve);
    }
    return Response.json(detail('b1', 'pending'));
  });
  const controller = new DeletionsController(client);
  const view = render(DeletionsWorkspace, { client, controller });
  expect(screen.getByText('Loading…')).toBeDefined();
  await fireEvent.click(await screen.findByRole('button', { name: /^Open batch from/ }));
  await screen.findByText('reviewed explicit selection');
  const table = screen.getByRole('table', { name: 'Staged deletions' });
  const refresh = controller.refresh();
  await waitFor(() => expect(lists).toBe(2));
  expect(screen.getByRole('table', { name: 'Staged deletions' })).toBe(table);
  expect(screen.queryByText('Loading…')).toBeNull();
  expect(screen.getByText('reviewed explicit selection')).toBeDefined();
  finish!(Response.json({ manifests: [batch('b1', 'pending')] }));
  await refresh;
  view.unmount(); controller.destroy();
});

it('refreshes execution counts when the open batch completes', async () => {
  let reads = 0, status = 'in_progress';
  const client = createAPIClient(async input => {
    if ((input as Request).url.endsWith('/deletions')) return Response.json({ manifests: [batch('active', status)] });
    reads++;
    return Response.json(detail('active', status, { execution: { succeeded: status === 'completed' ? 2 : 1, failed: 0 } }));
  });
  const controller = new DeletionsController(client);
  const view = render(DeletionsWorkspace, { client, controller });
  try {
    await fireEvent.click(await screen.findByRole('button', { name: /^Open batch from/ }));
    await screen.findByText('1 deleted · 0 failed');
    await controller.refresh();
    await tick();
    const panel = screen.getByRole('dialog', { name: /^Staged / });
    expect(within(panel).getByText('1 deleted · 0 failed')).toBeDefined();
    expect(within(panel).getByRole('button', { name: 'Cancel batch' })).toBeDefined();
    expect(reads).toBe(1);
    status = 'completed';
    await controller.refresh();
    await tick();
    expect(within(panel).getByText('Deleted')).toBeDefined();
    expect(within(panel).queryByRole('button', { name: 'Cancel batch' })).toBeNull();
    expect(await within(panel).findByText('2 deleted · 0 failed')).toBeDefined();
    expect(reads).toBe(2);
  } finally { view.unmount(); controller.destroy(); }
});

it('reads fresh progress when a batch is explicitly reopened', async () => {
  let succeeded = 0, reads = 0;
  const client = createAPIClient(async input => {
    if ((input as Request).url.endsWith('/deletions')) return Response.json({ manifests: [batch('active', 'in_progress')] });
    reads++;
    return Response.json(detail('active', succeeded ? 'completed' : 'in_progress', { execution: { succeeded, failed: 0 } }));
  });
  const controller = new DeletionsController(client);
  const view = render(DeletionsWorkspace, { client, controller });
  try {
    const row = await screen.findByRole('button', { name: /^Open batch from/ });
    await fireEvent.click(row);
    await screen.findByText('0 deleted · 0 failed');
    await fireEvent.click(row);
    expect(screen.queryByRole('dialog', { name: /^Staged / })).toBeNull();
    const beforeReopen = reads;
    succeeded = 2;
    await fireEvent.click(row);
    await screen.findByText('2 deleted · 0 failed');
    expect(reads).toBe(beforeReopen + 1);
  } finally { view.unmount(); controller.destroy(); }
});

import { taskCreationClient, taskLookup } from './fixtures.test-support';
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { describe, expect, it, vi } from 'vitest';
import { createAPIClient } from '../../api/client';
import { KataReadiness, kataReadinessKey } from '../../kata/kata-ready.svelte';
import AddToTaskDialog from './AddToTaskDialog.svelte';

function pendingCreate() {
  let respond!: (response: Response) => void;
  const response = new Promise<Response>(resolve => { respond = resolve; });
  const onclose = vi.fn();
  const client = createAPIClient(async (input) => {
    const request = input as Request;
    if (request.method === 'POST') return response;
    return Response.json(request.url.endsWith('/status') ? { state: 'ready', project: 'example' } : taskLookup());
  });
  render(AddToTaskDialog, { client, messageId: 42, title: 'Follow up', email: true, onclose });
  return { respond, onclose };
}

describe('Add to task', () => {
  it.each([[false, undefined], [true, undefined], [false, 'app://archive/']])('opens Kata evidence for email=%s and host link prefix %s when Kata is ready', async (email, base) => {
    const host = window as Window & { __KIT_UI_HOST_APP_LINK_BASE__?: string };
    host.__KIT_UI_HOST_APP_LINK_BASE__ = base;
    const client = createAPIClient(async (input) => {
      const path = new URL((input as Request).url).pathname;
      if (path.endsWith('/status')) return Response.json({ state: 'ready', project: 'example' });
      if (path.endsWith('/prepare')) return Response.json({ evidence: [{ id: 'one', passage: 'one', reference: { version: 1, kind: 'message', archive_uid: 'archive-example', message_id: 42, source_type: 'email', source_identifier: 'example', source_message_id: '42', message: { body_sha256: 'a'.repeat(64), start_rune: 0, end_rune: 5 } }, excerpt: 'Quote', display: {}, content_trust: 'untrusted' }] });
      return Response.json(taskLookup());
    });
    const readiness = new KataReadiness(client);
    let view: ReturnType<typeof render> | undefined;
    try {
      await waitFor(() => expect(readiness.ready).toBe(true));
      view = render(AddToTaskDialog, {
        props: { client, messageId: 42, title: 'Follow up', email, onclose: vi.fn() },
        context: new Map([[kataReadinessKey, readiness]])
      });
      if (email) {
        expect(screen.getByRole('dialog', { name: 'Add to task' })).toBeTruthy();
        await fireEvent.click(await screen.findByRole('radio', { name: 'Kata' }));
      }
      expect(screen.getByRole('dialog', { name: 'Add to Kata issue' })).toBeTruthy();
      expect(screen.getByRole('radiogroup', { name: 'Issue' })).toBeTruthy();
      expect(screen.queryByText('Issue')).toEqual(email ? expect.anything() : null);
      expect(await screen.findByRole('textbox', { name: 'Issue title' })).toHaveProperty('value', 'Follow up');
      expect(screen.getByRole('textbox', { name: 'Description' })).toHaveProperty('value', base ? 'app://archive/messages/42' : `${location.origin}/messages/42`);
    } finally { view?.unmount(); readiness.dispose(); delete host.__KIT_UI_HOST_APP_LINK_BASE__; }
  });

  it('guards the outer dialog while Kata saves', async () => {
    let finish!: (response: Response) => void;
    const pending = new Promise<Response>(resolve => { finish = resolve; });
    const reference = { version: 1, kind: 'message', archive_uid: 'archive-example', message_id: 42, source_type: 'email', source_identifier: 'example', source_message_id: '42', message: { body_sha256: 'a'.repeat(64), start_rune: 0, end_rune: 5 } };
    const client = createAPIClient(async input => {
      const request = input as Request;
      const path = new URL(request.url).pathname;
      if (path.endsWith('/status')) return Response.json({ state: 'ready', project: 'example' });
      if (path.endsWith('/prepare')) return Response.json({ evidence: [{ id: 'one', passage: 'one', reference, excerpt: 'Quote', display: {}, content_trust: 'untrusted' }] });
      if (request.method === 'POST') return pending;
      return Response.json(taskLookup());
    });
    const readiness = new KataReadiness(client);
    await waitFor(() => expect(readiness.ready).toBe(true));
    const onclose = vi.fn();
    const view = render(AddToTaskDialog, { props: { client, messageId: 42, title: 'Follow up', email: true, onclose }, context: new Map([[kataReadinessKey, readiness]]) });
    try {
      await fireEvent.click(await screen.findByRole('radio', { name: 'Kata' }));
      await screen.findByText('Quote');
      await waitFor(() => expect(screen.getByRole('button', { name: 'Create issue' })).toHaveProperty('disabled', false));
      await fireEvent.click(screen.getByRole('button', { name: 'Create issue' }));
      await fireEvent.click(screen.getByRole('button', { name: 'Close' }));
      expect(onclose).not.toHaveBeenCalled();
      finish(Response.json({ issue: { uid: 'one', ref: 'abcd', qualified_ref: 'example#abcd', project: 'example', title: 'Follow up', status: 'open', revision: '1' }, replayed: false }));
      await screen.findByRole('button', { name: 'Done' });
      expect(screen.queryByRole('radio', { name: 'Tasks' })).toBeNull();
      await fireEvent.click(screen.getByRole('button', { name: 'Close' }));
      expect(onclose).toHaveBeenCalledOnce();
    } finally { view.unmount(); readiness.dispose(); }
  });

  async function openWithKataReady(state: string, status: Promise<void> = Promise.resolve()) {
    const client = createAPIClient(async input => {
      const url = (input as Request).url;
      if (url.endsWith('/integrations/kata/status')) return Response.json({ state: 'ready', project: 'example' });
      if (url.endsWith('/status')) return status.then(() => Response.json({ state, project: 'example' }));
      return Response.json(taskLookup());
    });
    const readiness = new KataReadiness(client);
    await waitFor(() => expect(readiness.ready).toBe(true));
    const view = render(AddToTaskDialog, { props: { client, messageId: 42, title: 'Follow up', email: true, onclose: vi.fn() }, context: new Map([[kataReadinessKey, readiness]]) });
    return () => { view.unmount(); readiness.dispose(); };
  }

  it.each([['disabled', 'Kata'], ['ready', 'Tasks']])('opens on the right tab when the task service is %s and Kata is ready', async (state, selected) => {
    const dispose = await openWithKataReady(state);
    try {
      await screen.findByRole(state === 'ready' ? 'radiogroup' : 'textbox', { name: state === 'ready' ? 'Task' : 'Issue title' });
      expect(screen.getByRole('radio', { name: selected })).toHaveProperty('ariaChecked', 'true');
    } finally { dispose(); }
  });

  it('keeps the tab the user picked before the task service reports disabled', async () => {
    let report!: () => void;
    const dispose = await openWithKataReady('disabled', new Promise<void>(resolve => { report = resolve; }));
    try {
      await fireEvent.click(await screen.findByRole('radio', { name: 'Kata' }));
      await fireEvent.click(screen.getByRole('radio', { name: 'Tasks' }));
      report();
      await screen.findByText(/Task integration/);
      expect(screen.getByRole('radio', { name: 'Tasks' })).toHaveProperty('ariaChecked', 'true');
    } finally { dispose(); }
  });

  it('preserves drafts across provider changes', async () => {
    const client = createAPIClient(async (input) => {
      const request = input as Request;
      return Response.json(request.url.endsWith('/status') ? { state: 'ready', project: 'example' }
        : taskLookup());
    });
    const readiness = new KataReadiness(client);
    let view: ReturnType<typeof render> | undefined;
    try {
      await waitFor(() => expect(readiness.ready).toBe(true));
      view = render(AddToTaskDialog, {
        props: { client, messageId: 42, title: 'Follow up', email: true, onclose: vi.fn() },
        context: new Map([[kataReadinessKey, readiness]])
      });
      await fireEvent.input(await screen.findByRole('textbox', { name: 'Task title' }), { target: { value: 'Revised follow up' } });
      await fireEvent.input(screen.getByRole('textbox', { name: 'Description' }), { target: { value: 'Draft notes' } });
      await fireEvent.click(screen.getByRole('radio', { name: 'Kata' }));
      expect(screen.queryByRole('textbox', { name: 'Task title' })).toBeNull();
      await fireEvent.input(screen.getByLabelText('Issue title'), { target: { value: 'Kata draft' } });
      await fireEvent.input(screen.getByRole('textbox', { name: 'Description' }), { target: { value: 'Brief draft' } });
      await fireEvent.click(screen.getByRole('radio', { name: 'Tasks' }));
      await fireEvent.click(screen.getByRole('radio', { name: 'Kata' }));
      expect(screen.getByLabelText('Issue title')).toHaveProperty('value', 'Kata draft');
      expect(screen.getByRole('textbox', { name: 'Description' })).toHaveProperty('value', 'Brief draft');
      await fireEvent.click(screen.getByRole('radio', { name: 'Tasks' }));
      expect(await screen.findByRole('textbox', { name: 'Task title' })).toHaveProperty('value', 'Revised follow up');
      expect(screen.getByRole('textbox', { name: 'Description' })).toHaveProperty('value', 'Draft notes');
    } finally { view?.unmount(); readiness.dispose(); }
  });

  it('closes its single dialog when cancelling a new task', async () => {
    const onclose = vi.fn();
    const view = render(AddToTaskDialog, { client: taskCreationClient(), messageId: 42, title: 'Follow up', email: true, onclose });
    try {
      await screen.findByRole('button', { name: 'Cancel' });
      expect(screen.getAllByRole('dialog')).toHaveLength(1);
      await fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
      await waitFor(() => expect(onclose).toHaveBeenCalledOnce());
    } finally { view.unmount(); }
  });

  it.each(['ready', 'partial', 'stale'])('updates the task control when the index is %s', async state => {
    const client = createAPIClient(async input => {
      const url = (input as Request).url;
      if (url.includes('/search')) return Response.json({ tasks: [], truncated: false });
      return Response.json(url.endsWith('/status') ? { state: 'ready', project: 'example' } : taskLookup({ state, complete: state === 'ready' }));
    });
    const view = render(AddToTaskDialog, { client, messageId: 42, title: 'Follow up', email: true, onclose: vi.fn() });
    try {
      if (state === 'stale') {
        await screen.findByRole('alert');
        expect(screen.queryByRole('radio', { name: 'Existing' })).toBeNull();
      } else {
        const existing = await screen.findByRole('radio', { name: 'Existing' });
        expect(screen.getByRole('radiogroup', { name: 'Task' })).toBeTruthy();
        expect(screen.queryByText('Task')).toBeNull();
        await fireEvent.click(existing);
        expect(await screen.findByRole('searchbox', { name: 'Filter tasks' })).toBeDefined();
      }
    } finally { view.unmount(); }
  });

  it.each(['success', 'failure'])('guards dismissal while busy and releases it after %s', async (result) => {
    const { respond, onclose } = pendingCreate();
    await fireEvent.click(await screen.findByRole('button', { name: 'Create task' }));
    const close = screen.getByRole('button', { name: 'Close' });
    close.focus();
    await fireEvent.keyDown(close, { key: 'Escape' });
    const overlay = document.querySelector('.kit-modal-overlay')!;
    await fireEvent.pointerDown(overlay, { pointerId: 1 });
    await fireEvent.pointerUp(overlay, { pointerId: 1 });
    await fireEvent.click(overlay);
    await fireEvent.click(close);
    expect(onclose).not.toHaveBeenCalled();
    respond(result === 'success'
      ? Response.json({ task: { id: 'task-1', title: 'Follow up' } }, { status: 201 })
      : Response.json({ message: 'Unavailable' }, { status: 503 }));
    if (result === 'failure') {
      await screen.findByRole('alert');
      await fireEvent.keyDown(close, { key: 'Escape' });
      expect(onclose).toHaveBeenCalledOnce();
    } else await waitFor(() => expect(onclose).toHaveBeenCalledOnce());
  });
});

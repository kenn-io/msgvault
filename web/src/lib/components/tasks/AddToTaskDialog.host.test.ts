import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, expect, it, vi } from 'vitest';
import { createAPIClient } from '../../api/client';
import { KataReadiness, kataReadinessKey } from '../../kata/kata-ready.svelte';
import AddToTaskDialog from './AddToTaskDialog.svelte';
import { taskLookup } from './fixtures.test-support';

type HostWindow = Window & { __EMBEDDED_APP_LINK_BASE__?: string };
const host = window as HostWindow;

afterEach(() => {
  delete host.__EMBEDDED_APP_LINK_BASE__;
  vi.unstubAllGlobals();
});

async function createdBrief(): Promise<string> {
  const reference = { version: 1, kind: 'message', archive_uid: 'archive-example', message_id: 42, source_type: 'email', source_identifier: 'example', source_message_id: '42', message: { body_sha256: 'a'.repeat(64), start_rune: 0, end_rune: 5 } };
  let posted: { brief?: string } | undefined;
  const client = createAPIClient(async input => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    if (path.endsWith('/status')) return Response.json({ state: 'ready', project: 'example' });
    if (path.endsWith('/prepare')) return Response.json({ evidence: [{ id: 'one', passage: 'one', reference, excerpt: 'Quote', display: {}, content_trust: 'untrusted' }] });
    if (request.method === 'POST') {
      posted = await request.json();
      return Response.json({ issue: { uid: 'one', ref: 'abcd', qualified_ref: 'example#abcd', project: 'example', title: 'Follow up', status: 'open', revision: '1' }, replayed: false });
    }
    return Response.json(taskLookup());
  });
  const readiness = new KataReadiness(client);
  await waitFor(() => expect(readiness.ready).toBe(true));
  const view = render(AddToTaskDialog, { props: { client, messageId: 42, title: 'Follow up', email: false, onclose: vi.fn() }, context: new Map([[kataReadinessKey, readiness]]) });
  try {
    await screen.findByText('Quote');
    const description = screen.getByRole('textbox', { name: 'Description' }) as HTMLTextAreaElement;
    await waitFor(() => expect(screen.getByRole('button', { name: 'Create issue' })).toHaveProperty('disabled', false));
    await fireEvent.click(screen.getByRole('button', { name: 'Create issue' }));
    await screen.findByRole('button', { name: 'Done' });
    expect(posted?.brief).toBe(description.value);
    return description.value;
  } finally { view.unmount(); readiness.dispose(); }
}

it('links the task to the message through the prefix a host app supplies', async () => {
  host.__EMBEDDED_APP_LINK_BASE__ = 'app://archive/';
  expect(await createdBrief()).toBe('app://archive/messages/42');
});

it('links to the page address when a host app serves it on a loopback address without a prefix', async () => {
  vi.stubGlobal('location', { ...location, origin: 'http://127.0.0.1:8080' });
  expect(await createdBrief()).toBe('http://127.0.0.1:8080/messages/42');
});

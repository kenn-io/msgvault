import { disabledTaskLookup, taskOutboundMetadata } from '../tasks/fixtures.test-support';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { describe, expect, it, vi } from 'vitest';

import { createAPIClient } from '../../api/client';
import { chooseSelectOption } from '../../../test/kit-ui';
import type { ArchiveMessageDetail } from '../../archive/types';
import MessageCard from './MessageCard.svelte';

function detail(overrides: Partial<ArchiveMessageDetail> = {}): ArchiveMessageDetail {
  return {
    id: 42,
    conversationId: 7,
    subject: 'Quarterly plan',
    sender: 'Alice Example <alice@example.com>',
    recipients: ['bob@example.com'],
    sentAt: '2026-01-01T12:00:00Z',
    snippet: 'Plan preview',
    body: 'Plain text fallback.',
    attachments: [],
    ...overrides
  };
}

describe('MessageCard', () => {
  it('collapses to one line of sender, recipients, body, and date that expands on click', async () => {
    const onToggle = vi.fn();
    render(MessageCard, {
      props: { message: detail(), expanded: false, onToggle }
    });

    const collapsed = screen.getByRole('button', { expanded: false });
    expect(collapsed.hasAttribute('aria-label')).toBe(false);
    expect(collapsed.querySelector('.collapsed-sender')?.textContent).toBe('Alice Example');
    expect(collapsed.querySelector('.collapsed-recipients')?.textContent).toBe('to bob@example.com');
    expect(collapsed.getAttribute('aria-expanded')).toBe('false');

    await fireEvent.click(collapsed);
    expect(onToggle).toHaveBeenCalledWith(42);
  });

  it('marks an unsent draft when expanded and collapsed', async () => {
    const { rerender } = render(MessageCard, { message: detail({ isDraft: true }), expanded: true });
    expect(screen.getByText('Draft')).toBeTruthy();
    await rerender({ message: detail({ isDraft: true }), expanded: false });
    expect(screen.getByText('Draft')).toBeTruthy();
    await rerender({ message: detail(), expanded: false });
    expect(screen.queryByText('Draft')).toBeNull();
  });

  it('marks a source-deleted message when expanded and collapsed', async () => {
    const { rerender } = render(MessageCard, { message: detail({ deletedFromSource: true }), expanded: true });
    // Outside the sender's line, so the name keeps its width.
    expect(screen.getByText('Deleted from source').closest('.sender-line')).toBeNull();
    const recipients = document.querySelector('.recipients')!;
    expect(recipients.compareDocumentPosition(screen.getByText('Deleted from source')) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    await rerender({ message: detail({ deletedFromSource: true }), expanded: false });
    // Below the sender's line, so the date keeps its place.
    expect(screen.getByText('Deleted from source').closest('.collapsed-line')).toBeNull();
    await rerender({ message: detail(), expanded: false });
    expect(screen.queryByText('Deleted from source')).toBeNull();
  });

  it('names a collapsed non-mail message as deleted', () => {
    render(MessageCard, { message: detail({ messageType: 'linkedin', sender: 'Alice', deletedFromSource: true }), expanded: false });
    expect(screen.getByRole('button', { name: 'Expand message 42 from Alice, deleted from source' })).toBeTruthy();
  });

  it('links each imported linked message under the header, beside the meeting link', () => {
    render(MessageCard, { message: detail({ relatedMessageId: 5, linkedMessageIds: [8, 9] }), expanded: true });
    const links = screen.getAllByRole('link');
    expect(links.map((link) => [link.textContent?.trim(), link.getAttribute('href')])).toEqual([
      ['Open meeting', '/messages/5'],
      ['Linked message 8', '/messages/8'],
      ['Linked message 9', '/messages/9']
    ]);
  });

  it('folds a mail quote below the new words', () => {
    const body = 'Friday works for me.\n\nOn Mon, 2 Nov 2026, Bob <bob@example.com> wrote:\n> When can you meet?';
    const { container } = render(MessageCard, {
      props: { message: detail({ snippet: '', body, bodyHtml: '', messageType: 'email' }), expanded: true }
    });
    const pre = container.querySelectorAll('pre');
    expect(pre[0]?.textContent).toBe('Friday works for me.');
    expect(container.querySelector('details')?.textContent).toContain('When can you meet?');
  });

  it('uses the body, stored snippet, or subject for the collapsed preview', () => {
    const cases = [
      { body: 'Friday works.\nOn Mon, Bob wrote:\n> Old history', snippet: 'Friday works. On Mon, Bob wrote: > Old history', bodyHtml: '', expected: 'Friday works.' },
      { body: '', snippet: '> old words', bodyHtml: '', expected: 'Quarterly plan' },
      { body: '<p>Newsletter content</p><img src="https://example.com/image.png">', bodyHtml: '<p>Newsletter content</p><img src="/api/v1/files/1/content">', snippet: 'Newsletter content', expected: 'Newsletter content' }
    ];
    for (const { body, bodyHtml, snippet, expected } of cases) {
      const { container, unmount } = render(MessageCard, { message: detail({ messageType: 'email', body, bodyHtml, snippet }), expanded: false });
      expect(container.querySelector('.collapsed-snippet')?.textContent).toBe(expected);
      unmount();
    }
  });

  it('keeps non-address angle brackets in mail sender and recipient names', () => {
    const { container } = render(MessageCard, { message: detail({ messageType: 'email', sender: 'Sales <Europe>', recipients: ['Ana <ana@example.com>'] }), expanded: false });
    expect(container.querySelector('.collapsed-sender')?.textContent).toBe('Sales <Europe>');
    expect(container.querySelector('.collapsed-recipients')?.textContent).toBe('to Ana');
  });

  it('shows a chat reply and its reactions, but no reply line on mail', async () => {
    const reply = detail({ messageType: 'slack', replyToMessageId: 1, reactions: [{ type: 'emoji', value: '👎' }] });
    const replyTarget = detail({ id: 1, sender: 'Ann', snippet: 'Dinner on Friday?' });
    const { container, rerender } = render(MessageCard, { message: reply, replyTarget, expanded: false });
    expect(container.textContent).toContain('replying to Ann: Dinner on Friday?');
    expect(screen.getByText('Reactions: 👎')).toBeTruthy();
    await rerender({ message: reply, replyTarget, expanded: true });
    expect(container.textContent).toContain('replying to Ann: Dinner on Friday?');
    expect(screen.getByText('Reactions: 👎')).toBeTruthy();
    await rerender({ message: detail({ messageType: 'email', replyToMessageId: 1 }), replyTarget, expanded: true });
    expect(container.textContent).not.toContain('replying to');
  });

  it('counts repeated reactions collapsed and expanded', async () => {
    const reactions = ['like', 'dislike', 'like'].map((value) => ({ type: 'emoji', value }));
    const message = detail({ messageType: 'slack', reactions });
    const { rerender } = render(MessageCard, { message, expanded: false });
    expect(screen.getByText('Reactions: like ×2 dislike')).toBeTruthy();
    await rerender({ message, expanded: true });
    expect(screen.getByText('Reactions: like ×2 dislike')).toBeTruthy();
  });

  it('announces a collapsed chat draft', () => {
    render(MessageCard, { message: detail({ messageType: 'linkedin', sender: 'Alice', isDraft: true }), expanded: false });
    expect(screen.getByRole('button', { name: 'Expand draft message 42 from Alice' })).toBeTruthy();
  });

  it('names a collapsed chat card without stripping its sender', () => {
    const chat = render(MessageCard, { message: detail({ messageType: 'slack', sender: 'Alice <alice@example.com>' }), expanded: false });
    expect(chat.getByRole('button', { expanded: false }).getAttribute('aria-label')).toBe('Expand message 42 from Alice <alice@example.com>');
    expect(chat.container.querySelector('.collapsed-sender')?.textContent).toBe('Alice <alice@example.com>');
  });

  it('renders the expanded header directly: sender, recipients, date, subject, then the body', async () => {
    const { container } = render(MessageCard, {
      props: { message: detail({ bodyHtml: '<p>Formatted body</p>' }), expanded: true, anchor: true }
    });

    const card = screen.getByRole('article', { name: 'Message 42' });
    expect(card.getAttribute('aria-current')).toBe('true');
    expect(card.textContent).toContain('Alice Example <alice@example.com>');
    expect(card.textContent).toContain('to bob@example.com');
    expect(card.textContent).toContain('Quarterly plan');
    await waitFor(() => expect(container.querySelector('iframe')).not.toBeNull());
    // Body renders without any frame chrome to click through.
    expect(screen.queryByRole('button', { name: /Enter archived content/ })).toBeNull();
    expect(screen.queryByRole('button', { name: /HTML/ })).toBeNull();
  });

  it('links stored message attachments and meeting recordings for download', () => {
    const ordinary = render(MessageCard, { message: detail({ attachments: [{ id: 1, stored: true, filename: 'RE1.wav', mimeType: 'audio/wav', sizeBytes: 10 }] }), expanded: true });
    expect(screen.getByRole('link', { name: 'RE1.wav' }).getAttribute('href')).toBe('/api/v1/files/1/content');
    ordinary.unmount();
    render(MessageCard, {
      props: {
        message: detail({
          messageType: 'meeting_transcript',
          attachments: [
            { id: 1, stored: true, filename: 'RE1.wav', mimeType: 'audio/wav', sizeBytes: 10 },
            { id: 2, filename: 'RE2.wav', mimeType: 'audio/wav', sizeBytes: 0 }
          ]
        }),
        expanded: true
      }
    });

    const link = screen.getByRole('link', { name: 'RE1.wav' });
    expect(link.getAttribute('href')).toBe('/api/v1/files/1/content');
    expect(screen.queryByRole('link', { name: 'RE2.wav' })).toBeNull();
    expect(screen.getByText('RE2.wav (not downloaded)')).toBeTruthy();
  });

  it('collapses again from the expanded header', async () => {
    const onToggle = vi.fn();
    render(MessageCard, {
      props: { message: detail({ subject: '' }), expanded: true, onToggle }
    });

    await fireEvent.click(screen.getByRole('button', {
      name: 'Collapse message 42 from Alice Example <alice@example.com>'
    }));
    expect(onToggle).toHaveBeenCalledWith(42);
  });

  it('renders plain text on the theme surface when text mode is selected', () => {
    const { container } = render(MessageCard, {
      props: { message: detail({ bodyHtml: '<p>Formatted body</p>' }), expanded: true, viewMode: 'text' }
    });

    expect(container.querySelector('pre')?.textContent).toBe('Plain text fallback.');
    expect(container.querySelector('iframe')).toBeNull();
  });

  it('offers plain text through a small overflow control, defaulting to HTML', async () => {
    const onViewModeChange = vi.fn();
    render(MessageCard, {
      props: {
        message: detail({ bodyHtml: '<p>Formatted body</p>' }),
        expanded: true,
        onViewModeChange
      }
    });

    const menu = screen.getByRole('button', { name: /^More actions for .+ on / });
    const date = screen.getByRole('article').querySelector('time')!.textContent;
    expect(menu.getAttribute('aria-label')).toBe(`More actions for Alice Example <alice@example.com> on ${date}`);
    await fireEvent.click(menu);
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Show plain text' }));
    expect(onViewModeChange).toHaveBeenCalledWith(42, 'text');
  });

  it('switches the overflow control back to HTML from text mode', async () => {
    const onViewModeChange = vi.fn();
    render(MessageCard, {
      props: {
        message: detail({ bodyHtml: '<p>Formatted body</p>' }),
        expanded: true,
        viewMode: 'text',
        onViewModeChange
      }
    });

    await fireEvent.click(screen.getByRole('button', { name: /^More actions for .+ on / }));
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Show formatted HTML' }));
    expect(onViewModeChange).toHaveBeenCalledWith(42, 'html');
  });

  it('sanitizes framed HTML and blocks sender-controlled network requests', async () => {
    const { container } = render(MessageCard, {
      props: {
        message: detail({
          bodyHtml:
            '<script>parent.postMessage("stolen", "*")</script>' +
            '<img src="https://tracking.example/pixel.png">' +
            '<a href="//tracking.example/click">Open</a>' +
            '<p style="background:url(https://tracking.example/bg.png)">Safe text</p>'
        }),
        expanded: true
      }
    });

    await waitFor(() => expect(container.querySelector('iframe')?.getAttribute('srcdoc')).toContain('Safe text'));
    const srcdoc = container.querySelector('iframe')?.getAttribute('srcdoc') ?? '';
    expect(srcdoc).toContain('Content-Security-Policy');
    expect(srcdoc).toContain("default-src 'none'");
    // The only script is the same-origin static bridge; no inline script or
    // style survives into the archived document.
    expect(srcdoc.match(/<script\b/g)).toHaveLength(1);
    expect(srcdoc).toContain('src="http://localhost:3000/archived-frame.js"');
    expect(srcdoc).not.toMatch(/<script>|<style>/);
    expect(srcdoc).not.toContain('stolen');
    expect(srcdoc).not.toContain('tracking.example');
  });

  it('removes SVG URL attributes that can bypass HTML URL filtering', async () => {
    const { container } = render(MessageCard, {
      props: {
        message: detail({
          bodyHtml:
            '<svg><a xlink:href="https://tracking.example/click"><text>Open</text></a></svg>'
        }),
        expanded: true
      }
    });

    await waitFor(() => expect(container.querySelector('iframe')?.getAttribute('srcdoc')).toContain('Open'));
    const srcdoc = container.querySelector('iframe')?.getAttribute('srcdoc') ?? '';
    expect(srcdoc).toContain('Open');
    expect(srcdoc).not.toContain('tracking.example');
  });

  it('falls back to plain text when HTML contains only whitespace', () => {
    const { container } = render(MessageCard, {
      props: { message: detail({ bodyHtml: ' \n\t ' }), expanded: true }
    });

    expect(container.querySelector('pre')?.textContent).toBe('Plain text fallback.');
    expect(container.querySelector('iframe')).toBeNull();
    expect(screen.queryByRole('button', { name: /^More actions for .+ on / })).toBeNull();
  });

  it('passes its message scope to meeting export', async () => {
    const { meetingActions } = await import('../../meetings/fixtures.test-support');
    const requests: Request[] = [];
    const client = createAPIClient(async (input) => {
      const request = input as Request; requests.push(request.clone());
      return Response.json(request.url.endsWith('/context') ? { schema_version: 1, format: 'json', content: '{}', content_bytes: 2, truncated: false, omitted_message_ids: [] } : meetingActions());
    });
    render(MessageCard, {
      props: { client, message: detail({ messageType: 'meeting_transcript' }), expanded: true }
    });
    await fireEvent.click(screen.getByRole('button', { name: /^More actions for .+ on / }));
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Export meeting…' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Export meeting context' }));
    await expect(requests.find(request => request.url.endsWith('/context'))!.json()).resolves.toMatchObject({ message_ids: [42] });
  });

  it('gates task and meeting actions by message type', async () => {
    const { meetingActions } = await import('../../meetings/fixtures.test-support');
    const client = createAPIClient(async (input) => Response.json((input as Request).url.endsWith('/actions') ? meetingActions() : (input as Request).url.endsWith('/status') ? { state: 'ready' } : { state: 'ready', complete: true, tasks: [{ id: 'task-1', title: 'Review archived notes' }] }));
    const view = render(MessageCard, {
      props: { client, message: detail({ messageType: 'email' }), expanded: true }
    });

    expect(await screen.findByText('Review archived notes')).toBeDefined();
    expect(screen.queryByRole('region', { name: 'Action items' })).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: /^More actions for .+ on / }));
    expect(screen.queryByRole('menuitem', { name: 'Export meeting…' })).toBeNull();
    await fireEvent.keyDown(document, { key: 'Escape' });
    await view.rerender({ message: detail({ messageType: '' }) });
    expect(await screen.findByText('Review archived notes')).toBeDefined();
    await view.rerender({ message: detail({ messageType: 'meeting_transcript' }) });
    expect(await screen.findByRole('region', { name: 'Action items' })).toBeDefined();
    expect(screen.queryByText('Review archived notes')).toBeNull();
    await view.rerender({ message: detail({ messageType: 'meeting_note' }) });
    expect(screen.queryByRole('region', { name: 'Action items' })).toBeNull();
    expect(screen.queryByText('Review archived notes')).toBeNull();
    expect(screen.queryByRole('button', { name: /^More actions for .+ on / })).toBeNull();
  });

  it('falls back to plain text when HTML is rejected by sanitization', () => {
    const { container } = render(MessageCard, {
      props: {
        message: detail({ bodyHtml: '<p>Unsafe body</p>' }),
        expanded: true,
        sanitizationFailed: true
      }
    });

    expect(screen.getByRole('alert').textContent).toMatch(/could not render HTML/i);
    expect(container.querySelector('pre')).not.toBeNull();
    expect(container.querySelector('iframe')).toBeNull();
    expect(screen.queryByRole('button', { name: /^More actions for .+ on / })).toBeNull();
  });

  it('requests recordings once for an expanded card with attachments', async () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({ message_id: 42, recordings: [] }));
    const attachments = [{ id: 5, filename: 'voice.wav', mimeType: 'audio/wav', sizeBytes: 44 }];
    render(MessageCard, {
      props: { message: detail({ attachments }), expanded: true, client: createAPIClient(fetchFn) }
    });
    render(MessageCard, { props: { message: detail(), expanded: true, client: createAPIClient(fetchFn) } });
    render(MessageCard, {
      props: { message: detail({ attachments }), expanded: false, client: createAPIClient(fetchFn) }
    });

    await waitFor(() => expect(fetchFn.mock.calls.filter(([input]) => new URL((input as Request).url).pathname.endsWith('/recordings'))).toHaveLength(1));
    const request = fetchFn.mock.calls.find(([input]) => new URL((input as Request).url).pathname.endsWith('/recordings'))![0] as Request;
    expect(new URL(request.url).pathname).toBe('/api/v1/messages/42/recordings');
  });

  it('offers related copies on email only', () => {
    const fetchFn = vi.fn<typeof fetch>(async () => Response.json({}));
    const client = createAPIClient(fetchFn);
    const related = () => screen.queryByRole('button', { name: 'Related copies' });

    const first = render(MessageCard, { props: { message: detail(), expanded: true, client } });
    expect(related(), 'a message with no type is an email').not.toBeNull();
    first.unmount();
    const second = render(MessageCard, { props: { message: detail({ messageType: 'email' }), expanded: true, client } });
    expect(related()).not.toBeNull();
    second.unmount();
    for (const messageType of ['meeting_transcript', 'chat']) {
      const other = render(MessageCard, { props: { message: detail({ messageType }), expanded: true, client } });
      expect(related(), messageType).toBeNull();
      other.unmount();
    }
    render(MessageCard, { props: { message: detail(), expanded: true } });
    expect(related(), 'no client, no panel').toBeNull();
  });
});

it.each([{ state: 'ready', shown: true }, { state: 'disabled', shown: false }])('offers the Kata task flow when $state', async ({ state, shown }) => {
  const fetchFn = vi.fn<typeof fetch>(async (input) => {
    const path = new URL((input as Request).url).pathname;
    return Response.json(path.endsWith('/issues') ? { issues: [] } : { state, project: 'example' });
  });
  const { KataReadiness, kataReadinessKey } = await import('../../kata/kata-ready.svelte');
  const client = createAPIClient(fetchFn);
  const readiness = new KataReadiness(client);
  const context = new Map([[kataReadinessKey, readiness]]);
  const view = render(MessageCard, { props: { message: detail({ messageType: 'imessage' }), expanded: true, client }, context });
  const sibling = render(MessageCard, { props: { message: detail({ id: 43, messageType: 'imessage' }), expanded: true, client }, context });
  if (shown) {
    await fireEvent.click(await within(view.container).findByRole('button', { name: /^More actions for .+ on / }));
    expect(screen.getByRole('menuitem', { name: 'Add to task…' })).toBeDefined();
  } else {
    await waitFor(() => expect(readiness.absent).toBe(true));
    expect(screen.queryByRole('button', { name: /^More actions for .+ on / })).toBeNull();
  }
  expect(fetchFn.mock.calls.filter(([input]) => (input as Request).url.endsWith('/kata/status'))).toHaveLength(1);
  sibling.unmount();
  view.unmount();
  readiness.dispose();
});

it('refreshes links on close after a Kata comment fails after saving evidence', async () => {
  let saved = false;
  const initialLookups = new Set<string>();
  const issue = { uid: 'issue-uid', ref: 'abcd', qualified_ref: 'example#abcd', project: 'example', title: 'Follow up', status: 'open', revision: '1' };
  const reference = { version: 1, kind: 'message', archive_uid: 'archive-example', message_id: 42, source_type: 'email', source_identifier: 'archive@example.com', source_message_id: 'message-example', message: { body_sha256: 'a'.repeat(64), start_rune: 0, end_rune: 15 } };
  const client = createAPIClient(async (input) => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    if (path.endsWith('/status')) return Response.json({ state: 'ready', project: 'example' });
    if (path.endsWith('/messages/42/tasks')) { initialLookups.add('tasks'); return Response.json({ state: 'ready', complete: true, tasks: saved ? [{ id: 'task-1', title: 'Linked task' }] : [], outbound_metadata: taskOutboundMetadata }); }
    if (path.endsWith('/kata/open-issues')) return Response.json({ issues: [issue], truncated: false });
    if (path.endsWith('/kata/issues')) { initialLookups.add('kata'); return Response.json({ issues: saved ? [issue] : [], truncated: false }); }
    if (path.endsWith('/evidence/prepare')) return Response.json({ evidence: [{ id: 'evidence-1', passage: 'passage-1', reference, excerpt: 'Opening passage', display: { containing_title: 'Synthetic message' }, content_trust: 'untrusted' }] });
    if (path.endsWith('/issues/example%23abcd/evidence') && request.method === 'POST') {
      saved = true;
      return Response.json({ error: 'kata_unavailable', message: 'Comment failed' }, { status: 503 });
    }
    throw new Error(`Unexpected request: ${request.method} ${path}`);
  });
  const { KataReadiness, kataReadinessKey } = await import('../../kata/kata-ready.svelte');
  const readiness = new KataReadiness(client);
  const view = render(MessageCard, { props: { message: detail({ messageType: 'email' }), expanded: true, client }, context: new Map([[kataReadinessKey, readiness]]) });
  try {
    await waitFor(() => {
      expect(initialLookups.size).toBe(2);
      expect(screen.queryByText('Loading linked tasks…')).toBeNull();
      expect(screen.queryByText('Loading linked Kata issues…')).toBeNull();
    });
    await fireEvent.click(screen.getByRole('button', { name: /^More actions for .+ on / }));
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Add to task…' }));
    await fireEvent.click(await screen.findByRole('radio', { name: 'Kata' }));
    await screen.findByText('Opening passage');
    await fireEvent.click(screen.getByRole('radio', { name: 'Existing' }));
    await fireEvent.click(await screen.findByRole('radio', { name: 'Follow up · example#abcd' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Add quote' }));
    await screen.findByText('Comment failed');
    await fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(await screen.findByText('Follow up')).toBeDefined();
    expect(await screen.findByText('Linked task')).toBeDefined();
  } finally { view.unmount(); readiness.dispose(); }
});

it('clears a download error when its menu reopens', async () => {
  const client = createAPIClient(async (input) => (input as Request).url.includes('/cli/message/raw') ? Response.json({}, { status: 404 }) : Response.json(disabledTaskLookup()));
  render(MessageCard, { message: detail(), expanded: true, client });
  await fireEvent.click(screen.getByRole('button', { name: /^More actions for .+ on / }));
  await fireEvent.click(screen.getByRole('menuitem', { name: 'Download original' }));
  await screen.findByText('The original message isn’t available.');
  await fireEvent.click(screen.getByRole('button', { name: /^More actions for .+ on / }));
  expect(screen.queryByText('The original message isn’t available.')).toBeNull();
});

it('links exact participant IDs and leaves missing IDs as plain text', async () => {
  const onOpenPerson = vi.fn();
  const view = render(MessageCard, { message: detail({ sender: 'Same name', senderParticipantID: 11, recipients: ['Same name'], recipientParticipants: [{ display: 'Same name', participantID: 22 }] }), expanded: true, onOpenPerson });
  const people = screen.getAllByRole('button', { name: 'Same name' });
  await fireEvent.click(people[0]!);
  await fireEvent.click(people[1]!);
  expect(onOpenPerson.mock.calls).toEqual([[11], [22]]);
  await view.rerender({ message: detail() });
  expect(screen.getByText('Alice Example <alice@example.com>')).toBeDefined();
  expect(screen.queryByRole('button', { name: 'Alice Example <alice@example.com>' })).toBeNull();
  expect(screen.queryByRole('button', { name: 'bob@example.com' })).toBeNull();
});

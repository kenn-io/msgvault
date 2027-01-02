import { MEDIA } from '@kenn-io/kit-ui';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { describe, expect, it, vi } from 'vitest';

import { ExploreSelectionState } from '../../explore/state.svelte';
import type { EntryRow } from '../../explore/models';
import EverythingTable from './EverythingTable.svelte';
import { ExploreAPIError } from '../../explore/api';
import { loadFailureFrom } from '../../explore/loader.svelte';
import { scrollBoxOf } from './everything-table.test-support';

function row(index: number, overrides: Partial<EntryRow> = {}): EntryRow {
  return {
    key: `message:${index}`,
    kind: 'message',
    message_type: 'email',
    conversation_type: 'email',
    title: `Synthetic subject ${index}`,
    preview: `Synthetic excerpt ${index}`,
    occurred_at: '2026-07-18T12:00:00Z',
    source_id: 1,
    source_identifier: 'archive@example.com',
    source_type: 'gmail',
    participant_labels: ['Alice Example'],
    participant_ids: [1],
    attachment_count: 0,
    attachment_size: 0,
    has_attachments: false,
    deleted_from_source: false,
    message_count: 1,
    matched_sender_identities: [],
    matched_recipient_identities: [],
    match: {},
    ...overrides
  };
}

describe('EverythingTable', () => {
  it.each([
    { label: 'message sender', kind: 'message' as const, sender: 'Zoe Sender', expected: 'Zoe Sender' },
    { label: 'message roster without a sender', kind: 'message' as const, sender: undefined, expected: 'Alice Recipient, Zoe Sender' }
  ])('shows the $label on a phone', async ({ kind, sender, expected }) => {
    const originalMatchMedia = window.matchMedia;
    const media = vi.spyOn(window, 'matchMedia').mockImplementation(query => ({ ...originalMatchMedia(query), matches: query === MEDIA.compact }));
    try {
      const rendered = render(EverythingTable, {
        rows: [row(1, { kind, participant_labels: ['Alice Recipient', 'Zoe Sender'], ...(sender ? { sender_label: sender } : {}) })],
        selection: new ExploreSelectionState()
      });
      await waitFor(() => expect(rendered.container.querySelector('.phone-sender')?.textContent).toBe(expected));
    } finally {
      media.mockRestore();
    }
  });

  it('marks only the draft row beside its title', () => {
    render(EverythingTable, { rows: [row(1, { title: 'Sent' }), row(2, { title: 'Unsent', is_draft: true })] });
    expect(screen.getAllByText('Draft')).toHaveLength(1);
    expect(screen.getByText('Draft').closest('td')?.textContent).toContain('Unsent');
  });

  it.each(['table', 'cards'] as const)('marks source-deleted messages in the %s layout, but not a chat with some deleted', (layout) => {
    render(EverythingTable, {
      layout,
      rows: [
        row(1, { kind: 'email', title: 'Kept' }),
        row(2, { kind: 'email', title: 'Gone', deleted_from_source: true }),
        row(3, { kind: 'conversation', message_type: 'whatsapp', title: 'Partly gone', deleted_from_source: true })
      ]
    });
    const marked = screen.getByText('Deleted from source').closest('tr')!;
    expect(marked.textContent).toContain('Gone');
    // Its own line, so it takes no width from the subject.
    if (layout === 'table') expect(screen.getByText('Deleted from source').closest('.deleted-line')?.closest('td')?.classList).toContain('cell--title');
    if (layout === 'table') {
      expect(marked.textContent).not.toContain('unknown');
      expect(screen.getByText('Kept').closest('tr')?.textContent).toContain('Inbox unknown · Read status unknown');
    }
  });

  it.each([
    { columns: ['kind', 'people', 'excerpt', 'time'] as const, cell: 'cell--people' },
    { columns: ['kind', 'excerpt', 'time'] as const, cell: 'cell--excerpt' },
    { columns: ['kind', 'time'] as const, cell: 'cell--time' },
    { columns: ['kind'] as const, cell: 'cell--kind' }
  ])('keeps the deleted mark in $cell when the title column is hidden', ({ columns, cell }) => {
    render(EverythingTable, { columns: [...columns], rows: [row(1, { kind: 'email', deleted_from_source: true }), row(2, { kind: 'email' })] });
    expect(screen.getAllByText('Deleted from source')).toHaveLength(1);
    expect(screen.getByText('Deleted from source').closest('td')?.classList).toContain(cell);
  });

  it('keeps the deleted mark off the subject line on a phone', async () => {
    const originalMatchMedia = window.matchMedia;
    const media = vi.spyOn(window, 'matchMedia').mockImplementation(query => ({ ...originalMatchMedia(query), matches: query === MEDIA.compact }));
    try {
      render(EverythingTable, { rows: [row(1, { kind: 'email', deleted_from_source: true })] });
      await waitFor(() => expect(screen.getByText('Deleted from source').closest('td')?.classList).toContain('cell--excerpt'));
    } finally {
      media.mockRestore();
    }
  });

  it('sorts by the Time header on wide screens and leaves no hidden button on a phone', async () => {
    const onTimeSort = vi.fn();
    const wide = render(EverythingTable, { rows: [row(1)], timeSort: 'asc', onTimeSort });
    const header = within(wide.container).getByRole('columnheader', { name: /Time/ });
    expect(header.getAttribute('aria-sort')).toBe('ascending');
    await fireEvent.click(within(header).getByRole('button'));
    expect(onTimeSort).toHaveBeenCalledOnce();
    wide.unmount();

    const originalMatchMedia = window.matchMedia;
    const media = vi.spyOn(window, 'matchMedia').mockImplementation(query => ({ ...originalMatchMedia(query), matches: query === MEDIA.compact }));
    try {
      const phone = render(EverythingTable, { rows: [row(1)], timeSort: 'asc', onTimeSort });
      await waitFor(() => expect(phone.container.querySelector('.header-cell--time')?.classList.contains('kit-sr-only')).toBe(true));
      expect(within(phone.container).queryByRole('button', { name: /Time/ })).toBeNull();
    } finally {
      media.mockRestore();
    }
  });

  it('shows provider status unless single-value filters already state it', async () => {
    const email = row(1, { kind: 'email', inbox_state: 'inbox', read_state: 'unread' });
    const selection = new ExploreSelectionState();
    const rendered = render(EverythingTable, { rows: [email, row(2, { kind: 'email', source_type: 'mbox' })], selection });
    expect(screen.getByText('In Inbox · Unread at provider')).toBeDefined();
    expect(screen.queryByText('Inbox unknown · Read status unknown')).toBeNull();

    await rendered.rerender({ rows: [email], selection, filters: [{ dimension: 'inbox_state', values: ['inbox'] }] });
    expect(screen.getByText('Unread at provider')).toBeDefined();

    await rendered.rerender({
      rows: [email], selection,
      filters: [{ dimension: 'inbox_state', values: ['inbox'] }, { dimension: 'read_state', values: ['unread'] }]
    });
    expect(screen.queryByText('In Inbox · Unread at provider')).toBeNull();
    expect(screen.queryByText('Unread at provider')).toBeNull();

    await rendered.rerender({
      rows: [email], selection,
      filters: [{ dimension: 'inbox_state', values: ['inbox', 'unknown'] }, { dimension: 'read_state', values: ['unread', 'read'] }]
    });
    expect(screen.getByText('In Inbox · Unread at provider')).toBeDefined();
  });

  it('owns headers, virtual rows, and named states in one focusable grid', () => {
    const { rerender } = render(EverythingTable, {
      rows: [row(1)], selection: new ExploreSelectionState()
    });
    const grid = screen.getByRole('grid', { name: 'Messages results' });
    expect(screen.getAllByRole('grid')).toHaveLength(1);
    expect(grid.contains(screen.getByRole('columnheader', { name: 'Kind' }))).toBe(true);
    expect(grid.contains(screen.getByRole('row', { name: /Synthetic subject 1/ }))).toBe(true);

    void rerender({ rows: [], selection: new ExploreSelectionState(), error: 'Synthetic failure' });
    const cell = screen.getByText('Synthetic failure').closest('td');
    expect(cell).not.toBeNull();
    const stateRow = cell!.closest('tr');
    expect(stateRow).not.toBeNull();
    expect(grid.contains(stateRow)).toBe(true);
  });

  it('waits for computed row geometry before virtualizing and becomes ready reactively', async () => {
    document.documentElement.style.removeProperty('--table-row-height');
    document.documentElement.removeAttribute('data-density');
    const rendered = render(EverythingTable, {
      rows: [row(1)],
      selection: new ExploreSelectionState()
    });

    expect(screen.getByText('Preparing table layout…')).toBeDefined();
    expect(screen.queryByRole('row', { name: /Synthetic subject 1/ })).toBeNull();

    document.documentElement.style.setProperty('--table-row-height', '41px');
    document.documentElement.dataset.density = 'comfortable';

    await waitFor(() => expect(screen.getByRole('row', { name: /Synthetic subject 1/ })).toBeDefined());
    expect(screen.queryByText('Preparing table layout…')).toBeNull();
    expect(rendered.container.querySelector('[role="grid"]')?.getAttribute('aria-rowcount')).toBe('2');
  });

  it('marks the inspected row independently from bulk selection', () => {
    render(EverythingTable, {
      rows: [row(1), row(2)],
      selection: new ExploreSelectionState(),
      inspectedKey: 'message:2'
    });

    expect(screen.getByRole('row', { name: /Synthetic subject 1/ }).getAttribute('aria-current')).toBeNull();
    expect(screen.getByRole('row', { name: /Synthetic subject 2/ }).getAttribute('aria-current')).toBe('true');
  });

  it('reports rendered conversation rows for lazy exact counts and displays the result', async () => {
    const onVisibleRows = vi.fn();
    render(EverythingTable, {
      rows: [row(1, { kind: 'conversation', message_type: 'sms', match: { lexical_match_count: 3 } })],
      selection: new ExploreSelectionState(),
      onVisibleRows
    });

    await waitFor(() => expect(onVisibleRows).toHaveBeenCalledWith(['message:1']));
    expect(screen.getByText('3 lexical matches')).toBeDefined();
  });

  it('leaves row height to the computed CSS token with initial columns and textual modality', () => {
    render(EverythingTable, { rows: [row(1)], selection: new ExploreSelectionState() });

    const rendered = screen.getByRole('row', { name: /Email item/ });
    expect((rendered as HTMLElement).style.height).toBe('');
    expect(screen.getByRole('columnheader', { name: 'Kind' })).toBeDefined();
    expect(screen.getByRole('columnheader', { name: 'People / source' })).toBeDefined();
    expect(screen.getByRole('columnheader', { name: 'Attachments' }).querySelector('[aria-hidden="true"]')?.textContent).toBe('⌕');
    expect(screen.getByLabelText('Email item')).toBeDefined();
  });

  it('shows identity intersections on email rows without replacing participant labels', () => {
    render(EverythingTable, {
      rows: [
        row(1, {
          participant_labels: ['Original From Header <sender@example.test>'],
          matched_sender_identities: ['send-as@example.test'],
          matched_recipient_identities: ['masked@example.test']
        }),
        row(2, {
          message_type: 'sms',
          matched_sender_identities: ['hidden-non-email@example.test'],
          matched_recipient_identities: []
        }),
        row(3, {
          message_type: '',
          matched_sender_identities: ['legacy-email@example.test'],
          matched_recipient_identities: []
        })
      ],
      selection: new ExploreSelectionState()
    });

    const emailRow = screen.getByRole('row', { name: /Synthetic subject 1/ });
    expect(within(emailRow).getByText('Original From Header <sender@example.test>')).toBeDefined();
    expect(within(emailRow).getByText('Sent via: send-as@example.test')).toBeDefined();
    expect(within(emailRow).getByText('Via: masked@example.test')).toBeDefined();
    expect(screen.getByText('Sent via: legacy-email@example.test')).toBeDefined();
    expect(screen.queryByText('Sent via: hidden-non-email@example.test')).toBeNull();
  });

  it('omits blank participant labels instead of rendering a leading comma', () => {
    render(EverythingTable, {
      rows: [row(1, { participant_labels: ['', 'Charlie'] })],
      selection: new ExploreSelectionState()
    });

    const rendered = screen.getByRole('row', { name: /Synthetic subject 1/ });
    expect(within(rendered).getByText('Charlie')).toBeDefined();
    expect(rendered.textContent).not.toContain(', Charlie');
  });

  it('renders exactly the columns it is given', async () => {
    const rendered = render(EverythingTable, {
      rows: [row(1, { attachment_size: 2048 })],
      selection: new ExploreSelectionState()
    });

    expect(screen.queryByRole('columnheader', { name: 'Size' })).toBeNull();
    expect(screen.queryByText('Columns')).toBeNull();
    await rendered.rerender({ columns: ['title', 'size'] });

    expect(screen.getAllByRole('columnheader').map((header) => header.textContent?.trim()))
      .toEqual(['', 'Subject / title', 'Size']);
    expect(screen.getByRole('checkbox', { name: 'Select all selectable items' })).toBeDefined();
  });

  it('keeps keyboard focus on the grid while j/k move a stable keyed cursor', async () => {
    render(EverythingTable, {
      rows: [row(1), row(2), row(3)],
      selection: new ExploreSelectionState()
    });
    const grid = screen.getByRole('grid', { name: 'Messages results' });
    grid.focus();

    await fireEvent.keyDown(grid, { key: 'j' });
    await fireEvent.keyDown(grid, { key: 'j' });
    await fireEvent.keyDown(grid, { key: 'k' });

    expect(document.activeElement).toBe(grid);
    expect(grid.getAttribute('aria-activedescendant')).toContain('message-3a-2');
  });

  it('makes a checkbox row current, so Space next acts on that row', async () => {
    const selection = new ExploreSelectionState();
    const onActiveKey = vi.fn();
    render(EverythingTable, { rows: [row(1), row(2), row(3)], selection, onActiveKey });
    const grid = screen.getByRole('grid', { name: 'Messages results' });

    await fireEvent.click(screen.getByRole('checkbox', { name: 'Select Synthetic subject 2' }));
    expect(selection.isSelected('message:2')).toBe(true);
    expect(grid.getAttribute('aria-activedescendant')).toContain('message-3a-2');
    expect(onActiveKey).toHaveBeenLastCalledWith('message:2');

    await fireEvent.keyDown(grid, { key: ' ' });
    expect(selection.isSelected('message:2')).toBe(false);
    expect(selection.isSelected('message:1')).toBe(false);

    // A checkbox pressed while the keyboard is in the column headers brings
    // the keys back to the rows, so Space toggles that row, not a sort.
    grid.focus();
    await fireEvent.keyDown(grid, { key: 'Home' });
    await fireEvent.keyDown(grid, { key: 'ArrowUp' });
    const head = grid.querySelector('thead')!;
    expect(head.contains(document.activeElement)).toBe(true);
    const third = screen.getByRole('checkbox', { name: 'Select Synthetic subject 3' });
    await fireEvent.pointerDown(third);
    await fireEvent.click(third);
    expect(selection.isSelected('message:3')).toBe(true);
    expect(document.activeElement).toBe(grid);
    await fireEvent.keyDown(grid, { key: ' ' });
    expect(selection.isSelected('message:3')).toBe(false);
  });

  it('requests another cursor page when navigation or scrolling reaches the loaded boundary', async () => {
    const onLoadMore = vi.fn().mockResolvedValue(undefined);
    const view = render(EverythingTable, {
      rows: [row(1), row(2)],
      selection: new ExploreSelectionState(),
      hasMore: true,
      onLoadMore
    });
    const grid = screen.getByRole('grid', { name: 'Messages results' }) as HTMLDivElement;
    grid.focus();

    onLoadMore.mockImplementationOnce(() => view.rerender({ pageError: 'Could not load more' }));
    await fireEvent.keyDown(grid, { key: 'j' });
    await waitFor(() => expect(onLoadMore).toHaveBeenCalledOnce());
    onLoadMore.mockClear();
    await fireEvent.keyDown(grid, { key: 'j' });
    expect(onLoadMore).toHaveBeenCalledOnce();

    onLoadMore.mockClear();
    Object.defineProperty(scrollBoxOf(grid), 'scrollTop', { configurable: true, value: 36, writable: true });
    await fireEvent.scroll(scrollBoxOf(grid));
    expect(onLoadMore).toHaveBeenCalled();
  });

  it('loads the next page while 200 rows still lie ahead, and not on End', async () => {
    const onLoadMore = vi.fn().mockResolvedValue(undefined);
    const view = render(EverythingTable, {
      rows: Array.from({ length: 500 }, (_, index) => row(index)),
      hasMore: true,
      onLoadMore
    });
    const grid = screen.getByRole('grid', { name: 'Messages results' }) as HTMLDivElement;
    const box = scrollBoxOf(grid);
    grid.focus();
    Object.defineProperty(box, 'scrollTop', { configurable: true, value: 250 * 36, writable: true });
    await fireEvent.scroll(box);
    expect(onLoadMore).not.toHaveBeenCalled();

    box.scrollTop = 295 * 36;
    await fireEvent.scroll(box);
    expect(onLoadMore).toHaveBeenCalledOnce();

    onLoadMore.mockClear();
    await fireEvent.keyDown(grid, { key: 'End' });
    expect(onLoadMore).not.toHaveBeenCalled();

    await view.rerender({ pageError: 'Could not load more' });
    box.scrollTop = 295 * 36;
    await fireEvent.scroll(box);
    expect(onLoadMore).not.toHaveBeenCalled();

    box.scrollTop = 490 * 36;
    await fireEvent.scroll(box);
    expect(onLoadMore).toHaveBeenCalledOnce();
  });

  it.each([
    { key: 'j', start: 320 },
    { key: 'PageDown', start: 320 },
    { key: 'j', start: 499 }
  ])('requests one page on $key from row $start even if loading fails', async ({ key, start }) => {
    const props = { rows: Array.from({ length: 500 }, (_, index) => row(index)), focusedKey: `message:${start}` as const, hasMore: true };
    const onLoadMore = vi.fn(async () => { await view.rerender({ pageError: 'Could not load more' }); });
    const view = render(EverythingTable, { ...props, onLoadMore });
    const grid = screen.getByRole('grid', { name: 'Messages results' }) as HTMLDivElement;
    grid.focus();
    await fireEvent.keyDown(grid, { key });
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(onLoadMore).toHaveBeenCalledOnce();
  });

  it('uses lowercase a to select only non-overscan viewport rows', async () => {
    const selection = new ExploreSelectionState();
    render(EverythingTable, {
      rows: Array.from({ length: 20 }, (_, index) => row(index + 1)),
      selection
    });
    const grid = screen.getByRole('grid', { name: 'Messages results' });
    grid.focus();

    await fireEvent.keyDown(grid, { key: 'a' });

    expect(selection.count).toBe(10);
    expect(selection.selectedKeys(['message:1', 'message:10', 'message:11'])).toEqual([
      'message:1',
      'message:10'
    ]);
  });

  it('keeps the active stable key across reorder and reconciles manual scrolling to a rendered row', async () => {
    const selection = new ExploreSelectionState();
    const rows = Array.from({ length: 100 }, (_, index) => row(index + 1));
    const rendered = render(EverythingTable, { rows, selection });
    const grid = screen.getByRole('grid', { name: 'Messages results' }) as HTMLDivElement;
    grid.focus();
    await fireEvent.keyDown(grid, { key: 'j' });
    expect(grid.getAttribute('aria-activedescendant')).toContain('message-3a-2');

    await rendered.rerender({ rows: [row(100), ...rows.slice(0, 99)], selection });
    expect(grid.getAttribute('aria-activedescendant')).toContain('message-3a-2');

    // A manual scroll makes the first row in view active. Which rows VirtualTable
    // renders there needs real layout, so the browser suite checks that the
    // active row is rendered (everything-virtualization.spec.ts).
    const onActiveKey = vi.fn();
    await rendered.rerender({ rows: [row(100), ...rows.slice(0, 99)], selection, onActiveKey });
    Object.defineProperty(scrollBoxOf(grid), 'scrollTop', { configurable: true, value: 50 * 36, writable: true });
    await fireEvent.scroll(scrollBoxOf(grid));
    expect(onActiveKey).toHaveBeenLastCalledWith('message:50');
    expect(document.activeElement).toBe(grid);
  });

  it('reports a replacement stable key when search results remove the active row', async () => {
    const onActiveKey = vi.fn();
    const selection = new ExploreSelectionState();
    const rendered = render(EverythingTable, {
      rows: [row(1), row(2)],
      selection,
      focusedKey: 'message:2',
      onActiveKey
    });

    await rendered.rerender({ rows: [row(10), row(11)], selection, focusedKey: 'message:2', onActiveKey });

    await waitFor(() => expect(onActiveKey).toHaveBeenCalledWith('message:10'));
    expect(screen.getByRole('grid', { name: 'Messages results' }).getAttribute('aria-activedescendant'))
      .toContain('message-3a-10');
  });

  it('preserves a deep restoration key while its cursor pages are still loading', async () => {
    const onActiveKey = vi.fn();
    const selection = new ExploreSelectionState();
    const rendered = render(EverythingTable, {
      rows: [row(1), row(2)],
      selection,
      focusedKey: 'message:5000',
      restoring: true,
      onActiveKey
    });

    expect(onActiveKey).not.toHaveBeenCalled();
    expect(screen.getByRole('grid', { name: 'Messages results' }).getAttribute('aria-activedescendant')).toBeNull();

    await rendered.rerender({
      rows: [row(1), row(2), row(5000)],
      selection,
      focusedKey: 'message:5000',
      restoring: false,
      onActiveKey
    });
    await waitFor(() => expect(screen.getByRole('grid', { name: 'Messages results' })
      .getAttribute('aria-activedescendant')).toContain('message-3a-5000'));
    expect(onActiveKey).not.toHaveBeenCalled();
  });

  it('restores the keyed focus and scroll anchor supplied by URL state', async () => {
    render(EverythingTable, {
      rows: [row(1), row(2), row(3)],
      selection: new ExploreSelectionState(),
      focusedKey: 'message:3',
      scrollAnchor: { key: 'message:2', offset: 7 }
    });
    const grid = screen.getByRole('grid', { name: 'Messages results' }) as HTMLDivElement;
    await Promise.resolve();

    expect(grid.getAttribute('aria-activedescendant')).toContain('message-3a-3');
    expect(scrollBoxOf(grid).scrollTop).toBe(43);
  });

  it('reapplies a retained anchor across same-count result generations', async () => {
    const rows = Array.from({ length: 200 }, (_, index) => row(index + 1));
    const selection = new ExploreSelectionState();
    const rendered = render(EverythingTable, {
      rows,
      selection,
      generation: 1,
      restoring: true,
      focusedKey: 'message:150',
      scrollAnchor: { key: 'message:140', offset: 5 }
    });
    const grid = screen.getByRole('grid', { name: 'Messages results' }) as HTMLDivElement;
    await waitFor(() => expect(scrollBoxOf(grid).scrollTop).toBe(139 * 36 + 5));

    scrollBoxOf(grid).scrollTop = 0;
    await rendered.rerender({
      rows: rows.map((entry) => ({ ...entry, title: `Rebuilt ${entry.title}` })),
      selection,
      generation: 2,
      restoring: true,
      focusedKey: 'message:150',
      scrollAnchor: { key: 'message:140', offset: 5 }
    });

    await waitFor(() => expect(scrollBoxOf(grid).scrollTop).toBe(139 * 36 + 5));
  });

  it('does not discard the first real user scroll when a restored anchor was already at zero', async () => {
    const onScrollAnchor = vi.fn();
    render(EverythingTable, {
      rows: [row(1), row(2)],
      selection: new ExploreSelectionState(),
      scrollAnchor: { key: 'message:1', offset: 0 },
      onScrollAnchor
    });
    const grid = screen.getByRole('grid', { name: 'Messages results' }) as HTMLDivElement;
    await Promise.resolve();
    Object.defineProperty(scrollBoxOf(grid), 'scrollTop', { configurable: true, value: 36, writable: true });
    await fireEvent.scroll(scrollBoxOf(grid));

    expect(onScrollAnchor).toHaveBeenCalledWith('message:2', 0, 1);
  });

  it('supports Space, Shift range, A visible, x clear, and Enter open', async () => {
    const selection = new ExploreSelectionState();
    const onOpen = vi.fn();
    render(EverythingTable, { rows: [row(1), row(2), row(3)], selection, onOpen });
    const grid = screen.getByRole('grid', { name: 'Messages results' });
    grid.focus();

    await fireEvent.keyDown(grid, { key: ' ' });
    await fireEvent.keyDown(grid, { key: 'j' });
    await fireEvent.keyDown(grid, { key: 'j' });
    await fireEvent.keyDown(grid, { key: ' ', shiftKey: true });
    expect(selection.selectedKeys(['message:1', 'message:2', 'message:3'])).toHaveLength(3);

    await fireEvent.keyDown(grid, { key: 'x' });
    expect(selection.count).toBe(0);
    await fireEvent.keyDown(grid, { key: 'A', shiftKey: true });
    expect(selection.count).toBe(3);
    await fireEvent.keyDown(grid, { key: 'Enter' });
    expect(onOpen).toHaveBeenCalledWith(expect.objectContaining({ key: 'message:3' }));
  });

  describe('as conversation cards', () => {
    const chat = (index: number, overrides: Partial<EntryRow> = {}) => row(index, {
      kind: 'conversation',
      message_type: 'whatsapp',
      conversation_type: 'direct_chat',
      source_type: 'whatsapp',
      title: `Chat ${index}`,
      ...overrides
    });

    it('renders each row as a card with title, preview, channel, and a visible attachment count', () => {
      const rendered = render(EverythingTable, {
        layout: 'cards',
        rows: [chat(1, { preview: 'See you soon', has_attachments: true, attachment_count: 3, message_count: 12, read_state: 'unread' })],
        selection: new ExploreSelectionState()
      });

      expect(rendered.container.querySelectorAll('.cell--card')).toHaveLength(1);
      expect(screen.getByRole('columnheader', { name: 'Conversation' })).toBeDefined();
      const first = screen.getByRole('row', { name: /Chat 1/ });
      expect(within(first).getByText('See you soon')).toBeDefined();
      expect(first.querySelector('.attachments')?.textContent?.replace(/\s+/g, ' ').trim()).toBe('3 attachments');
      expect(within(first).getByRole('img', { name: 'Unread' })).toBeDefined();
      const line = rendered.container.querySelector<HTMLElement>('.data-row')!;
      expect(rendered.container.querySelectorAll('thead th')).toHaveLength(2);
      expect(line.querySelectorAll('td')).toHaveLength(2);
      expect(line.querySelector('.selection-cell')).not.toBeNull();
      expect(line.querySelector('.cell--card')).not.toBeNull();
      expect(line.querySelectorAll('.cell--kind, .cell--people, .cell--title')).toHaveLength(0);
    });

    it('shows a future date as a date and time', () => {
      const future = new Date(Date.now() + 3 * 24 * 3600 * 1000);
      const rendered = render(EverythingTable, { layout: 'cards', rows: [chat(1, { occurred_at: future.toISOString() })], selection: new ExploreSelectionState() });
      const text = rendered.container.querySelector('.card time')?.textContent ?? '';
      expect(text).toContain(new Intl.DateTimeFormat(undefined, { month: 'short', day: 'numeric', year: future.getFullYear() === new Date().getFullYear() ? undefined : 'numeric' }).format(future));
      expect(text).toContain(new Intl.DateTimeFormat(undefined, { timeStyle: 'short' }).format(future));
    });

    it('marks a card whose shown text is an unsent draft', () => {
      render(EverythingTable, { layout: 'cards', rows: [chat(1), chat(2, { is_draft: true })], selection: new ExploreSelectionState() });
      expect(screen.getAllByText('Draft')).toHaveLength(1);
    });

    it('shows the time of day so same-day cards differ', () => {
      const morning = new Date(2026, 6, 18, 7, 34).toISOString();
      const evening = new Date(2026, 6, 18, 19, 5).toISOString();
      const rendered = render(EverythingTable, {
        layout: 'cards',
        rows: [chat(1, { occurred_at: morning }), chat(2, { occurred_at: evening })],
        selection: new ExploreSelectionState()
      });
      const [first, second] = Array.from(rendered.container.querySelectorAll('.card time')).map((node) => node.textContent);
      expect(first).not.toBe(second);
    });

    it('labels and selects an unnamed chat by the person it is with', async () => {
      const selection = new ExploreSelectionState();
      render(EverythingTable, {
        layout: 'cards',
        rows: [chat(1, { title: 'Conversation', counterpart_label: 'Alice Martin' })],
        selection
      });
      await fireEvent.click(screen.getByRole('checkbox', { name: 'Select Alice Martin' }));
      expect(selection.isSelected('message:1')).toBe(true);
    });

    it('marks every selected card', async () => {
      const rendered = render(EverythingTable, { layout: 'cards', rows: [chat(1), chat(2), chat(3), chat(4)], selection: new ExploreSelectionState() });
      for (const box of screen.getAllByRole('checkbox', { name: /^Select Chat/ })) await fireEvent.click(box);
      expect(rendered.container.querySelectorAll('.data-row--selected')).toHaveLength(4);
    });
  });

  it('distinguishes loading, empty, and persistent cache-unavailable states', async () => {
    const selection = new ExploreSelectionState();
    const onRetry = vi.fn();
    const { rerender } = render(EverythingTable, { rows: [], selection, loading: true, onRetry });
    const skeleton = screen.getAllByTestId('everything-skeleton')[0]!;
    expect(skeleton.style.height).toBe('');
    const grid = screen.getByRole('grid', { name: 'Messages results' });
    expect(grid.getAttribute('aria-busy')).toBe('true');
    // While rows load, the grid claims no row count (-1 is ARIA's unknown).
    expect(grid.getAttribute('aria-rowcount')).toBe('-1');
    // A skeleton row has a cell under every column header, selection included.
    expect(skeleton.children).toHaveLength(screen.getAllByRole('columnheader').length);
    expect(skeleton.children).toHaveLength(7);

    void rerender({ rows: [], selection, loading: false });
    expect(screen.getByText('No items match this view')).toBeDefined();
    expect(grid.getAttribute('aria-rowcount')).toBe('2');

    await rerender({ rows: [], selection, loading: false, unfiltered: true });
    expect(screen.getByText('No items yet')).toBeDefined();
    expect(screen.queryByText('No items match this view')).toBeNull();
    expect(screen.queryByText(/clear filters/)).toBeNull();

    void rerender({
      rows: [],
      selection,
      loading: false,
      unavailable: {
        error: 'cache_unavailable',
        message: 'The analytical cache has not been built.',
        readiness: 'absent',
        recovery_action: 'msgvault build-cache'
      },
      onRetry
    });
    expect(screen.getByRole('alert').textContent).toContain('msgvault build-cache');
    expect(grid.getAttribute('aria-rowcount')).toBe('-1');
    await fireEvent.click(screen.getByRole('button', { name: 'Retry cache check' }));
    expect(onRetry).toHaveBeenCalledOnce();
    expect(screen.queryByText('No items match this view')).toBeNull();
  });

  it('presents cache initialization as automatic recovery', () => {
    const selection = new ExploreSelectionState();
    render(EverythingTable, {
      rows: [],
      selection,
      unavailable: {
        error: 'analytical_cache_unavailable',
        message: 'The analytical cache is being prepared',
        readiness: 'building',
        recovery_action: ''
      }
    });

    const alert = screen.getByRole('alert');
    expect(alert.textContent).toContain('Preparing analytical cache');
    expect(alert.textContent).toContain('This view will refresh automatically.');
    expect(alert.textContent).not.toContain('Rebuild it with');
    expect(screen.queryByRole('button', { name: 'Retry cache check' })).toBeNull();
  });

  it('keeps loaded rows visible with an inline retry when a cursor page fails', async () => {
    const selection = new ExploreSelectionState();
    const onLoadMore = vi.fn().mockResolvedValue(undefined);
    const onRetry = vi.fn();
    const { rerender } = render(EverythingTable, {
      rows: [row(1), row(2)],
      selection,
      hasMore: true,
      pageError: 'The next page could not be loaded.',
      onLoadMore,
      onRetry
    });

    expect(screen.getByRole('row', { name: /Synthetic subject 1/ })).toBeDefined();
    expect(screen.getByRole('alert').textContent).toContain('The next page could not be loaded.');
    await fireEvent.click(screen.getByRole('button', { name: 'Retry loading more' }));
    expect(onLoadMore).toHaveBeenCalledOnce();
    expect(onRetry).not.toHaveBeenCalled();

    await rerender({
      rows: [row(1), row(2)],
      selection,
      hasMore: false,
      pageError: 'Results changed while loading another page. Reload this view.',
      onLoadMore,
      onRetry
    });
    expect(screen.getByRole('row', { name: /Synthetic subject 2/ })).toBeDefined();
    expect(screen.queryByRole('button', { name: 'Retry loading more' })).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Reload view' }));
    expect(onRetry).toHaveBeenCalledOnce();
  });

  it.each<[string, unknown, string | undefined, string]>([
    ['a server error', new ExploreAPIError(500, { message: 'Synthetic crash' }), undefined, 'Error code: 500'],
    ['a bad search', new ExploreAPIError(400, { error: 'invalid_query', message: 'Unmatched quote in the search.' }),
      'Unmatched quote in the search.', 'Error code: 400'],
    ['a server out of resources', new ExploreAPIError(503, { error: 'query_resource_exhausted', message: 'Try narrowing the results with filters.' }),
      'Try narrowing the results with filters.', 'Error code: 503'],
    ['a code with no message', new ExploreAPIError(503, { error: 'query_resource_exhausted' }), undefined, 'Error code: 503'],
    ['no server answer', new TypeError('network unreachable'), undefined, "Couldn't reach the server. Error code: network"],
    ['no status', new Error('Synthetic failure'), undefined, 'Error code: unknown']
  ])('shows %s as a failed load with its code, retry, and copy', async (_name, cause, explanation, description) => {
    const onRetry = vi.fn();
    render(EverythingTable, {
      rows: [],
      selection: new ExploreSelectionState(),
      error: (cause as Error).message,
      loadFailure: loadFailureFrom(cause),
      onRetry
    });

    expect(screen.getByText(explanation ?? "Can't load messages")).toBeDefined();
    expect(Boolean(screen.queryByText("Can't load messages"))).toBe(!explanation);
    expect(screen.getByText(description)).toBeDefined();
    expect(screen.getByRole('button', { name: /Copy details/ })).toBeDefined();
    await fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(onRetry).toHaveBeenCalledOnce();
    expect(screen.queryByText('No items match this view')).toBeNull();
    expect(screen.getByRole('grid', { name: 'Messages results' }).getAttribute('aria-rowcount')).toBe('-1');
  });

  it('adds the action for an error the reader can fix below Try again, and copies the server message', async () => {
    const onclick = vi.fn();
    const onRetry = vi.fn();
    const writeText = vi.fn(async (_text: string) => {});
    vi.stubGlobal('navigator', { ...navigator, clipboard: { writeText } });
    try {
      render(EverythingTable, {
        rows: [],
        selection: new ExploreSelectionState(),
        error: 'Search by meaning is off.',
        loadFailure: loadFailureFrom(new ExploreAPIError(503, { error: 'vector_not_enabled', message: 'Vector search is not enabled.' })),
        errorAction: { label: 'Open Settings', onclick },
        onRetry
      });

      expect(screen.getByText('Search by meaning is off.')).toBeDefined();
      expect(screen.getByText('Error code: 503')).toBeDefined();
      await fireEvent.click(screen.getByRole('button', { name: 'Open Settings' }));
      expect(onclick).toHaveBeenCalledOnce();
      expect(onRetry).not.toHaveBeenCalled();
      await fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
      expect(onRetry).toHaveBeenCalledOnce();
      await fireEvent.click(screen.getByRole('button', { name: /Copy details/ }));
      await waitFor(() => expect(writeText).toHaveBeenCalledWith('Search by meaning is off.\nError code: 503\nVector search is not enabled.'));
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('leaves mail the cache lacks out of every kind of selection', async () => {
    const selection = new ExploreSelectionState();
    const fresh = { not_in_cache: true };
    render(EverythingTable, { rows: [row(1, fresh), row(2), row(3, fresh), row(4), row(5)], selection });
    const grid = screen.getByRole('grid', { name: 'Messages results' });
    const header = () => screen.getByRole<HTMLInputElement>('checkbox', { name: /all selectable items$/ });
    const blocked = screen.getAllByRole<HTMLInputElement>('checkbox', { name: /^Not in the cache yet/ });
    expect(blocked.map((box) => box.disabled)).toEqual([true, true]);
    grid.focus();

    await fireEvent.keyDown(grid, { key: ' ' });
    expect(selection.count).toBe(0);

    for (const select of [() => fireEvent.click(header()), () => fireEvent.keyDown(grid, { key: 'a' })]) {
      await select();
      expect([...selection.explicitKeys]).toEqual(['message:2', 'message:4', 'message:5']);
      expect([header().checked, header().indeterminate]).toEqual([true, false]);
      selection.clear();
    }

    await fireEvent.click(await screen.findByRole('checkbox', { name: 'Select Synthetic subject 2' }));
    const last = screen.getByRole('checkbox', { name: 'Select Synthetic subject 4' });
    await fireEvent.pointerDown(last, { shiftKey: true });
    await fireEvent.click(last, { shiftKey: true });
    expect([...selection.explicitKeys]).toEqual(['message:2', 'message:4']);

    selection.clear();
    selection.mode = 'all_matching';
    await waitFor(() => expect(grid.querySelectorAll('tr[aria-selected="true"]')).toHaveLength(3));
    expect(screen.getAllByRole('checkbox', { name: /^Unselect Synthetic/ })).toHaveLength(3);
    expect(blocked.map((box) => box.checked)).toEqual([false, false]);
  });
});

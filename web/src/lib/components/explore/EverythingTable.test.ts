import { readFileSync } from 'node:fs';

import { MEDIA } from '@kenn-io/kit-ui';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { compile } from 'svelte/compiler';
import { describe, expect, it, vi } from 'vitest';

import { ExploreSelectionState } from '../../explore/state.svelte';
import type { EntryRow } from '../../explore/models';
import EverythingTable from './EverythingTable.svelte';
import { formatShortDateTime } from '../../util/format';
import { ExploreAPIError } from '../../explore/api';
import { loadFailureFrom } from '../../explore/loader.svelte';

/** [ids, classes, elements] of a selector, with `:where()` weightless. */
function specificity(selector: string): number {
  const flat = selector.replace(/:where\([^)]*\)/g, '').replace(/:not\(/g, '(');
  const ids = (flat.match(/#[\w-]+/g) ?? []).length;
  const classes = (flat.match(/\.[\w-]+|\[[^\]]*\]|(?<!:):[\w-]+/g) ?? []).length;
  return ids * 10000 + classes * 100 + (flat.match(/(?:^|[\s>+~])[a-z][\w-]*/gi) ?? []).length;
}

/** The selector of the rule that sets `background` on `el`, as a hovered row would match. */
function winningBackgroundSelector(el: Element): string {
  const source = readFileSync('src/lib/components/explore/EverythingTable.svelte', 'utf8');
  const scope = [...el.classList].find((name) => name.startsWith('svelte-')) ?? '';
  const css = (compile(source, { filename: 'EverythingTable.svelte', css: 'external' }).css?.code ?? '').replace(/svelte-[a-z0-9]+/g, scope);
  const rules = [...css.matchAll(/([^{}]+)\{([^{}]*)\}/g)].filter(([, , body]) => /(^|[;\s])background\s*:/.test(body));
  let best = { selector: '', weight: -1 };
  for (const [, list] of rules) {
    for (const selector of list.split(',').map((part) => part.trim())) {
      try {
        if (!el.matches(selector.replace(/:hover/g, ''))) continue;
      } catch {
        continue;
      }
      const weight = specificity(selector);
      if (weight >= best.weight) best = { selector, weight };
    }
  }
  return best.selector;
}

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
    const failure = screen.getByText('Synthetic failure');
    expect(failure.closest('[role="gridcell"]')?.closest('[role="row"]')).not.toBeNull();
  });

  it('waits for computed row geometry before virtualizing and becomes ready reactively', async () => {
    document.documentElement.style.removeProperty('--table-row-height');
    document.documentElement.removeAttribute('data-density');
    const rendered = render(EverythingTable, {
      rows: [row(1)],
      selection: new ExploreSelectionState()
    });

    expect(screen.getByText('Preparing table layout…')).toBeDefined();
    expect(rendered.container.querySelector('.virtual-spacer')).toBeNull();

    document.documentElement.style.setProperty('--table-row-height', '41px');
    document.documentElement.dataset.density = 'comfortable';

    await waitFor(() => {
      const spacer = rendered.container.querySelector<HTMLElement>('.virtual-spacer');
      expect(spacer?.style.height).toBe('41px');
    });
    expect(screen.getByRole('row', { name: /Synthetic subject 1/ })).toBeDefined();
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
    expect(screen.getByRole('columnheader', { name: 'Attachments' }).textContent).toBe('⌕');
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
    expect(screen.getByRole('checkbox', { name: 'Select all loaded items' })).toBeDefined();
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
  });

  it('requests another cursor page when navigation or scrolling reaches the loaded boundary', async () => {
    const onLoadMore = vi.fn().mockResolvedValue(undefined);
    render(EverythingTable, {
      rows: [row(1), row(2)],
      selection: new ExploreSelectionState(),
      hasMore: true,
      onLoadMore
    });
    const grid = screen.getByRole('grid', { name: 'Messages results' }) as HTMLDivElement;
    grid.focus();

    await fireEvent.keyDown(grid, { key: 'j' });
    await fireEvent.keyDown(grid, { key: 'j' });
    expect(onLoadMore).toHaveBeenCalled();

    onLoadMore.mockClear();
    Object.defineProperty(grid, 'scrollTop', { configurable: true, value: 36, writable: true });
    await fireEvent.scroll(grid);
    expect(onLoadMore).toHaveBeenCalled();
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

    Object.defineProperty(grid, 'scrollTop', { configurable: true, value: 50 * 36, writable: true });
    await fireEvent.scroll(grid);
    await waitFor(() => {
      const active = grid.getAttribute('aria-activedescendant');
      expect(active).toBeTruthy();
      expect(document.getElementById(active!)).toBeDefined();
      expect(document.getElementById(active!)).not.toBeNull();
    });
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
    expect(grid.scrollTop).toBe(43);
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
    await waitFor(() => expect(grid.scrollTop).toBe(139 * 36 + 5));

    grid.scrollTop = 0;
    await rendered.rerender({
      rows: rows.map((entry) => ({ ...entry, title: `Rebuilt ${entry.title}` })),
      selection,
      generation: 2,
      restoring: true,
      focusedKey: 'message:150',
      scrollAnchor: { key: 'message:140', offset: 5 }
    });

    await waitFor(() => expect(grid.scrollTop).toBe(139 * 36 + 5));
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
    Object.defineProperty(grid, 'scrollTop', { configurable: true, value: 36, writable: true });
    await fireEvent.scroll(grid);

    expect(onScrollAnchor).toHaveBeenCalledWith('message:2', 0);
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
        rows: [
          chat(1, { preview: 'See you soon', has_attachments: true, attachment_count: 3, message_count: 12, read_state: 'unread' }),
          chat(2, { title: 'Conversation', counterpart_label: 'Bob', conversation_type: 'group_chat', sender_label: 'Bob', preview: 'Second', participant_labels: ['Bob', 'Cleo', 'Me'] })
        ],
        selection: new ExploreSelectionState()
      });

      expect(rendered.container.querySelectorAll('.cell--card')).toHaveLength(2);
      expect(screen.getByRole('columnheader', { name: 'Conversation' })).toBeDefined();
      const first = screen.getByRole('row', { name: /Chat 1/ });
      expect(within(first).getByText('See you soon')).toBeDefined();
      expect(first.querySelector('.attachments')?.textContent?.replace(/\s+/g, ' ').trim()).toBe('3 attachments');
      expect(within(first).getByRole('img', { name: 'Unread' })).toBeDefined();
      const line = rendered.container.querySelector<HTMLElement>('.data-row')!;
      expect(line.style.getPropertyValue('--row-template')).toBe('32px minmax(0, 1fr)');
      expect(line.querySelector('.selection-cell')).not.toBeNull();
      expect(line.querySelector('.cell--card')).not.toBeNull();
      expect(line.querySelectorAll('.cell--kind, .cell--people, .cell--title')).toHaveLength(0);
    });

    it('dates a card with the short date and time, even when the date is in the future', () => {
      const future = new Date(Date.now() + 3 * 24 * 3600 * 1000).toISOString();
      const rendered = render(EverythingTable, { layout: 'cards', rows: [chat(1, { occurred_at: future })], selection: new ExploreSelectionState() });
      expect(rendered.container.querySelector('.card time')?.textContent).toBe(formatShortDateTime(future));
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
      expect(first).toBe(formatShortDateTime(morning));
      expect(second).toBe(formatShortDateTime(evening));
      expect(first).not.toBe(second);
      expect(first).toMatch(/7:34/);
    });

    it('labels the checkbox of an unnamed chat by the person it is with', () => {
      render(EverythingTable, {
        layout: 'cards',
        rows: [chat(1, { title: 'Conversation', counterpart_label: 'Alice Martin' }), chat(2, { title: '+EAA=', counterpart_label: '+EAA=', participant_labels: ['+EAA='] })],
        selection: new ExploreSelectionState()
      });
      expect(screen.getByRole('checkbox', { name: 'Select Alice Martin' })).toBeDefined();
      expect(screen.getByRole('checkbox', { name: 'Select +EAA=' })).toBeDefined();
    });

    it('selects, navigates, and pages like the table', async () => {
      const selection = new ExploreSelectionState();
      const onLoadMore = vi.fn().mockResolvedValue(undefined);
      render(EverythingTable, { layout: 'cards', rows: [chat(1), chat(2)], selection, hasMore: true, onLoadMore });
      const grid = screen.getByRole('grid', { name: 'Messages results' });
      grid.focus();

      await fireEvent.click(screen.getByRole('checkbox', { name: 'Select Chat 2' }));
      expect(selection.isSelected('message:2')).toBe(true);

      await fireEvent.keyDown(grid, { key: 'k' });
      expect(grid.getAttribute('aria-activedescendant')).toContain('message-3a-1');
      await fireEvent.keyDown(grid, { key: 'j' });
      await fireEvent.keyDown(grid, { key: 'j' });
      expect(onLoadMore).toHaveBeenCalled();
    });

    it('keeps the selected fill on every card, even or hovered', async () => {
      const rendered = render(EverythingTable, { layout: 'cards', rows: [chat(1), chat(2), chat(3), chat(4)], selection: new ExploreSelectionState() });
      for (const box of screen.getAllByRole('checkbox', { name: /^Select Chat/ })) await fireEvent.click(box);
      const rows = [...rendered.container.querySelectorAll('.data-row--selected')];
      expect(rows).toHaveLength(4);
      for (const el of rows) expect(winningBackgroundSelector(el)).toContain('data-row--selected');
    });

    it('keeps the checkbox and the card in their own columns on a phone', async () => {
      const originalMatchMedia = window.matchMedia;
      const media = vi.spyOn(window, 'matchMedia').mockImplementation(query => ({ ...originalMatchMedia(query), matches: query === MEDIA.compact }));
      try {
        const rendered = render(EverythingTable, { layout: 'cards', rows: [chat(1)], selection: new ExploreSelectionState() });
        const line = rendered.container.querySelector<HTMLElement>('.data-row')!;
        expect(line.style.getPropertyValue('--row-template')).toBe('32px minmax(0, 1fr)');
        expect(line.querySelector('.selection-cell')).not.toBeNull();
        expect(line.querySelector('.cell--card')).not.toBeNull();
        expect(line.querySelectorAll('.cell--kind, .cell--people, .cell--title')).toHaveLength(0);
      } finally {
        media.mockRestore();
      }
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
    expect(grid.getAttribute('aria-rowcount')).toBeNull();
    const skeletonTemplate = skeleton.style.getPropertyValue('--row-template').trim();
    const headerTemplate = screen.getByRole('row', { name: /Kind/ }).style.getPropertyValue('--row-template').trim();
    expect(skeletonTemplate).not.toBe('');
    expect(headerTemplate).not.toBe('');
    expect(skeletonTemplate).toBe(headerTemplate);
    expect(skeleton.children).toHaveLength(7);

    void rerender({ rows: [], selection, loading: false });
    expect(screen.getByText('No items match this view')).toBeDefined();
    expect(grid.getAttribute('aria-rowcount')).toBe('2');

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
    expect(grid.getAttribute('aria-rowcount')).toBeNull();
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
    expect(screen.getByRole('grid', { name: 'Messages results' }).getAttribute('aria-rowcount')).toBeNull();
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
});

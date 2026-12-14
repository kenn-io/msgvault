import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte';
import { describe, expect, it, vi } from 'vitest';

import GroupTable from './GroupTable.svelte';

describe('GroupTable', () => {
  const rows = [
    { key: '7', label: 'Example source', count: 12, estimated_bytes: 2048, latest_at: '2026-07-18T12:00:00Z' },
    { key: '8', label: 'Second source', count: 5, estimated_bytes: 512, latest_at: '2026-07-17T12:00:00Z' }
  ];

  it.each([
    { dimension: 'source', inspected: false, expected: 5 },
    { dimension: 'source', inspected: true, expected: 3 },
    { dimension: 'month', inspected: false, expected: 6 },
    { dimension: 'month', inspected: true, expected: 4 },
  ] as const)('keeps $dimension grid tracks aligned with cells when inspected=$inspected', ({ dimension, inspected, expected }) => {
    const clientWidth = vi.spyOn(HTMLElement.prototype, 'clientWidth', 'get').mockReturnValue(1000);
    try {
      const row = { key: dimension === 'month' ? '2026-07' : '7', label: 'Example', count: 1, estimated_bytes: 1, latest_at: '2026-07-18T12:00:00Z', ...(dimension === 'month' ? { total_items: 2 } : {}) };
      render(GroupTable, { rows: [row], dimension, inspectedKey: inspected ? `group:${dimension}:${row.key}` : null, onDrill: vi.fn() });
      const grid = screen.getByRole('grid', { name: `Messages grouped by ${dimension}` });
      const tracks = grid.style.getPropertyValue('--group-columns').split(/\s+(?![^()]*\))/);
      const dataRow = within(grid).getAllByRole('row')[1]!;
      expect(Number(grid.getAttribute('aria-colcount'))).toBe(expected);
      expect(within(dataRow).getAllByRole('gridcell')).toHaveLength(expected);
      expect(tracks).toHaveLength(expected);
    } finally { clientWidth.mockRestore(); }
  });

  it('owns headers, virtual rows, and named states in one focusable grid', async () => {
    const rendered = render(GroupTable, { rows, dimension: 'source', onDrill: vi.fn() });
    const grid = screen.getByRole('grid', { name: 'Messages grouped by source' });
    expect(screen.getAllByRole('grid')).toHaveLength(1);
    expect(grid.contains(screen.getByRole('columnheader', { name: 'Group' }))).toBe(true);
    expect(grid.contains(screen.getByRole('row', { name: /Example source/ }))).toBe(true);

    await rendered.rerender({ rows: [], dimension: 'source', onDrill: vi.fn(), error: 'Synthetic failure' });
    const failure = screen.getByText('Synthetic failure');
    expect(failure.closest('[role="gridcell"]')?.closest('[role="row"]')).not.toBeNull();
    expect(grid.getAttribute('aria-rowcount')).toBeNull();

    await rendered.rerender({ rows: [], dimension: 'source', onDrill: vi.fn(), loading: true, error: '' });
    expect(screen.getByRole('status').textContent).toContain('Loading grouped results');
    expect(grid.getAttribute('aria-rowcount')).toBeNull();

    await rendered.rerender({ rows: [], dimension: 'source', onDrill: vi.fn(), loading: false, error: '' });
    expect(screen.getByText('No groups match this view.')).toBeDefined();
    expect(grid.getAttribute('aria-rowcount')).toBe('2');
  });

  it('leaves aggregate row height to CSS and drills with keyboard focus retained', async () => {
    const onDrill = vi.fn();
    render(GroupTable, { rows, dimension: 'source', onDrill });
    const grid = screen.getByRole('grid', { name: 'Messages grouped by source' });
    const first = screen.getByRole('row', { name: /Example source/ });

    expect((first as HTMLElement).style.height).toBe('');
    grid.focus();
    await fireEvent.keyDown(grid, { key: 'j' });
    await fireEvent.keyDown(grid, { key: 'Enter' });

    expect(document.activeElement).toBe(grid);
    expect(onDrill).toHaveBeenCalledWith(expect.objectContaining({ key: '8' }));
    expect(first.getAttribute('aria-rowindex')).toBe('2');
  });

  it('does not let a focused drill control bubble Enter into grid navigation', async () => {
    const onDrill = vi.fn();
    render(GroupTable, { rows, dimension: 'source', onDrill });
    const drill = screen.getByRole('button', { name: 'Show items in Example source' });

    drill.focus();
    await fireEvent.keyDown(drill, { key: 'Enter' });
    expect(onDrill).not.toHaveBeenCalled();
    await fireEvent.click(drill);
    expect(onDrill).toHaveBeenCalledOnce();
  });

  it('renders cache and request failures exclusively with retry', async () => {
    const onRetry = vi.fn();
    const rendered = render(GroupTable, {
      rows: [],
      dimension: 'source',
      onDrill: vi.fn(),
      unavailable: {
        error: 'cache_unavailable',
        message: 'The analytical cache has not been built.',
        readiness: 'absent',
        recovery_action: 'msgvault build-cache'
      },
      onRetry
    });

    expect(screen.getByRole('alert').textContent).toContain('msgvault build-cache');
    expect(screen.getByRole('grid', { name: 'Messages grouped by source' }).getAttribute('aria-rowcount')).toBeNull();
    expect(screen.queryByText('No groups match this view.')).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Retry cache check' }));
    expect(onRetry).toHaveBeenCalledOnce();

    await rendered.rerender({
      rows: [], dimension: 'source', onDrill: vi.fn(), error: 'Grouped query failed.',
      unavailable: undefined, onRetry
    });
    const failedCell = () => screen.getByRole('button', { name: 'Try again' }).closest('[role="gridcell"]')!.textContent;
    expect(failedCell()).toContain('Grouped query failed.');
    expect(screen.queryByText('No groups match this view.')).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(onRetry).toHaveBeenCalledTimes(2);

    await rendered.rerender({
      rows: [], dimension: 'source', onDrill: vi.fn(), workspaceLabel: 'Files', error: 'Grouped query failed.',
      loadFailure: { code: 500, unreachable: false }, unavailable: undefined, onRetry
    });
    expect(failedCell()).toContain("Can't load files");
    expect(failedCell()).toContain('Error code: 500');
    await fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
    expect(onRetry).toHaveBeenCalledTimes(3);

    await rendered.rerender({
      rows: [], dimension: 'source', onDrill: vi.fn(), workspaceLabel: 'Files', error: 'The search index is still building.',
      loadFailure: { code: 503, unreachable: false, explained: true },
      unavailable: undefined, onRetry
    });
    expect(failedCell()).toContain('The search index is still building.');
    expect(failedCell()).toContain('Error code: 503');

    const onclick = vi.fn();
    const writeText = vi.fn(async (_text: string) => {});
    vi.stubGlobal('navigator', { ...navigator, clipboard: { writeText } });
    try {
      await rendered.rerender({
        rows: [], dimension: 'source', onDrill: vi.fn(), error: 'Search by meaning is off.',
        loadFailure: { code: 503, unreachable: false, message: 'Vector search is not enabled.' },
        errorAction: { label: 'Open Settings', onclick }, unavailable: undefined, onRetry
      });
      await fireEvent.click(screen.getByRole('button', { name: 'Open Settings' }));
      expect(onclick).toHaveBeenCalledOnce();
      await fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
      expect(onRetry).toHaveBeenCalledTimes(4);
      await fireEvent.click(screen.getByRole('button', { name: /Copy details/ }));
      await vi.waitFor(() => expect(writeText).toHaveBeenCalledWith(expect.stringContaining('Vector search is not enabled.')));
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('keeps loaded groups visible with an inline retry when a cursor page fails', async () => {
    const onLoadMore = vi.fn().mockResolvedValue(undefined);
    const onRetry = vi.fn();
    const rendered = render(GroupTable, {
      rows,
      dimension: 'source',
      hasMore: true,
      pageError: 'The next group page could not be loaded.',
      onDrill: vi.fn(),
      onLoadMore,
      onRetry
    });

    expect(screen.getByRole('row', { name: /Example source/ })).toBeDefined();
    expect(screen.getByRole('alert').textContent).toContain('The next group page could not be loaded.');
    await fireEvent.click(screen.getByRole('button', { name: 'Retry loading more' }));
    expect(onLoadMore).toHaveBeenCalledOnce();
    expect(onRetry).not.toHaveBeenCalled();

    await rendered.rerender({
      rows,
      dimension: 'source',
      hasMore: false,
      pageError: 'Results changed while loading another page. Reload this view.',
      onDrill: vi.fn(),
      onLoadMore,
      onRetry
    });
    expect(screen.getByRole('row', { name: /Second source/ })).toBeDefined();
    expect(screen.queryByRole('button', { name: 'Retry loading more' })).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Reload view' }));
    expect(onRetry).toHaveBeenCalledOnce();
  });

  it('uses the observed viewport, durable group key and one-based virtual row indices', async () => {
    let resizeCallback: ResizeObserverCallback | undefined;
    const observe = vi.fn();
    const disconnect = vi.fn();
    vi.stubGlobal('ResizeObserver', class {
      constructor(callback: ResizeObserverCallback) { resizeCallback = callback; }
      observe = observe;
      disconnect = disconnect;
    });
    const onActiveKey = vi.fn();
    const onScrollAnchor = vi.fn();
    const manyRows = Array.from({ length: 200 }, (_, index) => ({
      key: String(index + 1), label: `Source ${index + 1}`, count: index + 1,
      estimated_bytes: 10, latest_at: '2026-07-18T12:00:00Z'
    }));
    render(GroupTable, {
      rows: manyRows,
      dimension: 'source',
      onDrill: vi.fn(),
      focusedKey: 'group:source:150',
      scrollAnchor: { key: 'group:source:150', offset: 5 },
      onActiveKey,
      onScrollAnchor
    });
    const grid = screen.getByRole('grid', { name: 'Messages grouped by source' }) as HTMLDivElement;
    Object.defineProperty(grid, 'clientHeight', { configurable: true, value: 720 });
    resizeCallback?.([], {} as ResizeObserver);

    await waitFor(() => expect(grid.scrollTop).toBe(149 * 36 + 5));
    expect(observe).toHaveBeenCalledWith(grid);
    expect(grid.querySelectorAll('[role="row"]').length).toBeLessThan(40);
    expect(grid.getAttribute('aria-activedescendant')).toContain('150');
    expect(onActiveKey).not.toHaveBeenCalled();
    vi.unstubAllGlobals();
  });

  it('reapplies an exact anchor when a retained same-count result gets a new generation', async () => {
    const onActiveKey = vi.fn();
    const onScrollAnchor = vi.fn();
    const manyRows = Array.from({ length: 200 }, (_, index) => ({
      key: String(index + 1), label: `Source ${index + 1}`, count: index + 1,
      estimated_bytes: 10, latest_at: '2026-07-18T12:00:00Z'
    }));
    const rendered = render(GroupTable, {
      rows: manyRows,
      dimension: 'source',
      generation: 1,
      restoring: true,
      focusedKey: 'group:source:150',
      scrollAnchor: { key: 'group:source:140', offset: 5 },
      onDrill: vi.fn(),
      onActiveKey,
      onScrollAnchor
    });
    const grid = screen.getByRole('grid', { name: 'Messages grouped by source' }) as HTMLDivElement;
    await waitFor(() => expect(grid.scrollTop).toBe(139 * 36 + 5));
    await fireEvent.scroll(grid);
    expect(onActiveKey).not.toHaveBeenCalled();
    expect(onScrollAnchor).not.toHaveBeenCalled();

    grid.scrollTop = 0;
    await rendered.rerender({
      rows: manyRows.map((row) => ({ ...row, label: `Rebuilt ${row.label}` })),
      dimension: 'source',
      generation: 2,
      restoring: true,
      focusedKey: 'group:source:150',
      scrollAnchor: { key: 'group:source:140', offset: 5 },
      onDrill: vi.fn(),
      onActiveKey,
      onScrollAnchor
    });

    await waitFor(() => expect(grid.scrollTop).toBe(139 * 36 + 5));
    await fireEvent.scroll(grid);
    expect(grid.getAttribute('aria-activedescendant')).toContain('source-3A150');
    expect(onActiveKey).not.toHaveBeenCalled();
    expect(onScrollAnchor).not.toHaveBeenCalled();
  });

  it('keeps a multi-dimension anchor authoritative when restoration completes', async () => {
    const onActiveKey = vi.fn();
    const onScrollAnchor = vi.fn();
    const manyRows = Array.from({ length: 200 }, (_, index) => ({
      key: String(index + 1), label: `Group ${index + 1}`, count: index + 1,
      estimated_bytes: 10, latest_at: '2026-07-18T12:00:00Z'
    }));
    const rendered = render(GroupTable, {
      rows: manyRows,
      dimension: 'source',
      generation: 1,
      restoring: true,
      focusedKey: 'group:source:150',
      scrollAnchor: { key: 'group:source:140', offset: 5 },
      onDrill: vi.fn(),
      onActiveKey,
      onScrollAnchor
    });
    const grid = screen.getByRole('grid', { name: 'Messages grouped by source' }) as HTMLDivElement;
    await waitFor(() => expect(grid.scrollTop).toBe(139 * 36 + 5));

    await rendered.rerender({
      rows: manyRows,
      dimension: 'month',
      generation: 2,
      restoring: true,
      focusedKey: 'group:month:150',
      scrollAnchor: { key: 'group:month:140', offset: 5 },
      onDrill: vi.fn(),
      onActiveKey,
      onScrollAnchor
    });
    await waitFor(() => expect(grid.scrollTop).toBe(139 * 36 + 5));
    await fireEvent.scroll(grid);
    expect(onActiveKey).not.toHaveBeenCalled();
    expect(onScrollAnchor).not.toHaveBeenCalled();

    await rendered.rerender({
      rows: manyRows,
      dimension: 'month',
      generation: 2,
      restoring: false,
      focusedKey: 'group:month:150',
      scrollAnchor: { key: 'group:month:140', offset: 5 },
      onDrill: vi.fn(),
      onActiveKey,
      onScrollAnchor
    });

    await waitFor(() => expect(grid.scrollTop).toBe(139 * 36 + 5));
    expect(grid.getAttribute('aria-activedescendant')).toContain('month-3A150');
  });

  it('removes the drill affordance when drilling is disabled', async () => {
    const onDrill = vi.fn();
    render(GroupTable, { rows, dimension: 'kind', drillable: false, onDrill });
    expect(screen.queryAllByRole('button', { name: /Show items in/ })).toHaveLength(0);
    const grid = screen.getByRole('grid');
    grid.focus();
    await fireEvent.keyDown(grid, { key: 'Enter' });
    expect(onDrill).not.toHaveBeenCalled();
    await fireEvent.dblClick(screen.getAllByRole('row')[1]!);
    expect(onDrill).not.toHaveBeenCalled();
  });

  it('inspects row clicks once and drills only through the button', async () => {
    const onInspect = vi.fn();
    const onDrill = vi.fn();
    render(GroupTable, { rows, dimension: 'source', onDrill, onInspect });

    const row = screen.getByRole('row', { name: /Example source/ });
    await fireEvent.click(row);
    expect(onInspect).toHaveBeenCalledWith(rows[0]);
    expect(onInspect).toHaveBeenCalledTimes(1);
    await fireEvent.pointerDown(row);
    await fireEvent.click(row);
    expect(onInspect).toHaveBeenCalledTimes(2);
    const button = screen.getByRole('button', { name: 'Show items in Example source' });
    await fireEvent.pointerDown(button);
    await fireEvent.click(button);
    expect(onInspect).toHaveBeenCalledTimes(2);
    expect(onDrill).toHaveBeenCalledExactlyOnceWith(rows[0]);
  });

  it('marks the inspected aggregate independently from keyboard focus', () => {
    render(GroupTable, {
      rows,
      dimension: 'source',
      focusedKey: 'group:source:7',
      inspectedKey: 'group:source:8',
      onDrill: vi.fn()
    });
    expect(screen.getByRole('row', { name: /Example source/ }).getAttribute('aria-current')).toBeNull();
    expect(screen.getByRole('row', { name: /Second source/ }).getAttribute('aria-current')).toBe('true');
  });
  it('keeps a later month page share relative to every grouped item', () => {
    const onDrill = vi.fn();
    const row = { key: '2022-05', label: '2022-05', count: 20, total_items: 1000, estimated_bytes: 200, latest_at: '2022-05-31T12:00:00Z' };
    render(GroupTable, { rows: [row], dimension: 'month', onDrill });
    expect(screen.getByRole('columnheader', { name: 'Share' })).toBeDefined();
    expect(screen.getByTitle('2% of 1,000 items').firstElementChild?.getAttribute('style')).toContain('width: 2%');
  });

  it('updates a source name when its type arrives after the rows', async () => {
    const props = { rows: [{ key: '7', label: 'fixture-granola', count: 1, estimated_bytes: 1, latest_at: '2024-01-01T12:00:00Z' }], dimension: 'source' as const, onDrill: vi.fn() };
    const view = render(GroupTable, props);
    expect(screen.getByText('fixture-granola')).toBeDefined();
    await view.rerender({ ...props, sources: new Map([['7', { type: 'granola', identifier: 'fixture-granola' }]]) });
    expect(screen.getByText('Granola')).toBeDefined();
    expect(screen.getByTitle('fixture-granola')).toBeDefined();
    view.unmount();
  });
});

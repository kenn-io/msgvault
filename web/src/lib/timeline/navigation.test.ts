import { describe, expect, it } from 'vitest';
import { NAVIGATION_ITEMS, workspaceLabel } from '../components/shell/navigation';
import { defaultExploreURLState, parseExploreURLState, serializeExploreURLState } from '../explore/state.svelte';

describe('Timeline navigation', () => {
  it('is reachable in the sidebar and survives URL serialization', () => {
    expect(NAVIGATION_ITEMS.find((item) => item.id === 'timeline')?.label).toBe('Timeline');
    expect(workspaceLabel('timeline')).toBe('Timeline');
    const url = serializeExploreURLState({ ...defaultExploreURLState, workspace: 'timeline' });
    expect(parseExploreURLState(url).workspace).toBe('timeline');
    expect(parseExploreURLState('?workspace=timeline').workspace).toBe('timeline');
  });

  it('keeps the tab, date, person, and anchor in the URL', () => {
    const state = { ...defaultExploreURLState, workspace: 'timeline' as const, timelineTab: 'person' as const, timelineDate: '2026-10-20', timelineWith: 'person:7', timelineAround: 'msg:14' };
    const restored = parseExploreURLState(serializeExploreURLState(state));
    expect(restored).toMatchObject({ workspace: 'timeline', timelineTab: 'person', timelineDate: '2026-10-20', timelineWith: 'person:7', timelineAround: 'msg:14' });
    // A link to another workspace does not carry them.
    expect(serializeExploreURLState({ ...state, workspace: 'everything' })).not.toContain('timeline');
  });

  it('drops timeline state a link cannot mean', () => {
    const restored = parseExploreURLState(`?workspace=timeline&explore=${encodeURIComponent(JSON.stringify({
      timelineTab: 'week', timelineDate: '2026-02-30', timelineWith: 7, timelineAround: `  ${'x'.repeat(600)}`,
    }))}`);
    expect(restored).toMatchObject({ timelineTab: 'day', timelineDate: '', timelineWith: '', timelineAround: '' });
    expect(parseExploreURLState(`?workspace=timeline&explore=${encodeURIComponent(JSON.stringify({ timelineWith: '  Alex Example ' }))}`).timelineWith).toBe('Alex Example');
  });
});

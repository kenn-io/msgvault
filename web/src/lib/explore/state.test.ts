import { beforeEach, describe, expect, it, vi } from 'vitest';
import { waitFor } from '@testing-library/svelte';

import type {
  ExplorePredicate,
  ExploreSelection,
  ExploreURLState,
  SearchProvenance
} from './models';
import {
  ExploreSelectionState,
  ExploreState,
  defaultExploreURLState,
  parseExploreURLState,
  serializeExploreURLState
} from './state.svelte';
import { createAllMatchingSelection, predicateFingerprint } from './selection';
import { SEARCH_MODE_PREFERENCE_KEY, searchModePreference } from '../search/modes';

beforeEach(() => searchModePreference.reset());

describe('Explore URL state', () => {
  it('keeps oldest first in the link and sends newest first only while relevance ranks', () => {
    const oldest = {
      ...defaultExploreURLState, workspace: 'everything', sort: [{ field: 'occurred_at', direction: 'asc' }]
    } satisfies ExploreURLState;
    const parsed = parseExploreURLState(serializeExploreURLState(oldest));
    expect(parsed.sort).toEqual([{ field: 'occurred_at', direction: 'asc' }]);

    const state = new ExploreState(null);
    try {
      state.commitNavigation({ sort: parsed.sort });
      expect(state.predicate().sort).toEqual([{ field: 'occurred_at', direction: 'asc' }]);
      state.commitNavigation({ query: 'invoice', searchMode: 'full_text' });
      expect(state.predicate().sort).toEqual([{ field: 'occurred_at', direction: 'asc' }]);
      state.commitNavigation({ searchMode: 'semantic' });
      expect(state.predicate().sort).toEqual([{ field: 'occurred_at', direction: 'desc' }]);
      expect(state.current.sort).toEqual([{ field: 'occurred_at', direction: 'asc' }]);
    } finally {
      state.destroy();
    }

    for (const sort of [[{ field: 'occurred_at', direction: 'sideways' }], [{ field: 'size', direction: 'asc' }], []]) {
      const search = `?explore=${encodeURIComponent(JSON.stringify({ schemaVersion: defaultExploreURLState.schemaVersion, sort }))}`;
      expect(parseExploreURLState(search).sort).toEqual([{ field: 'occurred_at', direction: 'desc' }]);
    }
  });

  it.each([
    ['Back', 'stay'], ['Back', 'leave'], ['click', 'leave']
  ] as const)('holds Back to an unindexed entry from dirty Settings, then handles %s and %s', async (navigation, outcome) => {
    window.history.replaceState(null, '', '/?workspace=files');
    window.history.pushState({ exploreIndex: 3 }, '', '/?workspace=settings');
    const state = new ExploreState(window);
    const go = vi.spyOn(window.history, 'go');
    const popped = () => new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }));
    let leave!: () => void;
    let stay: (() => void) | undefined;
    state.holdLeave = (next, restore) => { leave = next; stay = restore; return true; };
    try {
      window.history.back();
      await popped();
      expect(state.current.workspace).toBe('settings');
      expect(window.location.search).toBe('?workspace=files');

      if (navigation === 'click') {
        state.commitWorkspace('sources');
        expect(state.current.workspace).toBe('settings');
        expect(window.location.search).toBe('?workspace=settings&mode=full_text');
      }
      state.holdLeave = undefined;
      if (outcome === 'leave') {
        leave();
        expect(state.current.workspace).toBe(navigation === 'click' ? 'sources' : 'files');
        expect(window.location.search).toBe(navigation === 'click' ? '?workspace=sources&mode=full_text' : '?workspace=files');
        if (navigation === 'click') window.history.back();
        else window.history.forward();
        await popped();
      } else if (navigation === 'Back') {
        stay?.();
      }
      expect(state.current.workspace).toBe('settings');
      expect(window.location.search).toBe(navigation === 'Back' && outcome === 'leave' ? '?workspace=settings' : '?workspace=settings&mode=full_text');
      expect(go).not.toHaveBeenCalled();
      window.history.back();
      await popped();
      expect(state.current.workspace).toBe('files');
      expect(window.location.search).toBe('?workspace=files');
    } finally {
      go.mockRestore();
      state.destroy();
    }
  });

  it.each([
    ['unindexed', 'stay'], ['unindexed', 'leave'], ['indexed', 'leave']
  ] as const)('closes Past runs over an %s history destination and handles %s', async (destination, outcome) => {
    window.history.replaceState(null, '', '/?workspace=sources');
    if (destination === 'unindexed') window.history.pushState({ exploreIndex: 3 }, '', '/?workspace=settings');
    const state = new ExploreState(window);
    if (destination === 'indexed') state.commitWorkspace('settings');
    let leave!: () => void;
    let stay: (() => void) | undefined;
    try {
      state.openOperationHistory({ operationKind: 'source_sync' });
      state.commitNavigation({ operationRunID: `op2.${'a'.repeat(32)}.exampleRun` });
      const settingsIndex = window.history.state.exploreIndex;
      state.holdLeave = (next, restore) => { leave = next; stay = restore; return true; };
      const popped = new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }));
      window.history.go(-3);
      await popped;
      if (destination === 'indexed') await waitFor(() => expect(window.history.state.exploreIndex).toBe(settingsIndex));
      expect(state.current).toMatchObject({ workspace: 'settings', operationHistory: false,
        operationKind: '', operationRunID: null });
      if (destination === 'unindexed') {
        expect(window.location.search).toBe('?workspace=sources');
        expect(window.history.state).toBeNull();
      }
      state.holdLeave = undefined;
      if (outcome === 'leave') {
        leave();
        if (destination === 'indexed') await waitFor(() => expect(state.current.workspace).toBe('sources'));
      } else {
        stay!();
        expect(state.current.workspace).toBe('settings');
        expect(parseExploreURLState(window.location.search)).toMatchObject({ workspace: 'settings', operationHistory: false });
        const back = new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }));
        window.history.back();
        await back;
      }
      expect(state.current).toMatchObject({ workspace: 'sources', operationHistory: false });
      expect(parseExploreURLState(window.location.search).workspace).toBe('sources');
      if (destination === 'unindexed') {
        expect(window.location.search).toBe('?workspace=sources');
        expect(window.history.state).toBeNull();
      }
    } finally {
      state.destroy();
    }
  });

  it.each([
    ['Forward', false], ['Settings click', false], ['Settings click', true],
  ] as const)('drops a held Back when %s returns to Settings first, indexed entry: %s', async (navigation, indexed) => {
    window.history.replaceState(null, '', indexed ? '/?workspace=sources' : '/?workspace=files');
    if (!indexed) window.history.pushState({ exploreIndex: 3 }, '', '/?workspace=settings');
    const state = new ExploreState(window);
    const popped = () => new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }));
    const cancel = vi.fn();
    try {
      if (indexed) {
        state.commitWorkspace('settings');
        state.commitWorkspace('files');
        window.history.back();
        await popped();
      }
      state.holdLeave = () => true;
      window.history.back();
      await popped();
      if (indexed) await waitFor(() => expect(window.location.search).toBe('?workspace=settings&mode=full_text'));
      state.cancelHeldLeave = cancel;
      if (navigation === 'Forward') {
        window.history.forward();
        await popped();
      } else {
        state.commitWorkspace('settings');
      }
      expect(cancel).toHaveBeenCalledOnce();
      expect(state.current.workspace).toBe('settings');
      state.holdLeave = undefined;
      window.history.back();
      await popped();
      if (navigation === 'Settings click') {
        if (indexed) expect(state.current.workspace).toBe('settings');
        window.history.back();
        await popped();
      }
      expect(state.current.workspace).toBe(indexed ? 'sources' : 'files');
      expect(window.location.search).toBe(indexed ? '?workspace=sources&mode=full_text' : '?workspace=files');
    } finally {
      state.destroy();
    }
  });


  it('closes Past runs while holding a departure from dirty Settings', () => {
    window.history.replaceState(null, '', '/?workspace=settings');
    const state = new ExploreState(window);
    let leave!: () => void;
    state.holdLeave = (next) => { leave = next; return true; };
    try {
      state.openOperationHistory({ operationKind: 'source_sync', operationRunID: `op2.${'a'.repeat(32)}.exampleRun` });
      state.commitNavigation({ workspace: 'sources', operationHistory: false,
        operationKind: '', operationRunID: null });
      expect(state.current).toMatchObject({ workspace: 'settings', operationHistory: false,
        operationKind: '', operationRunID: null });
      state.holdLeave = undefined;
      leave();
      expect(state.current).toMatchObject({ workspace: 'sources', operationHistory: false });
    } finally {
      state.destroy();
    }
  });

  it.each([
    ['back', 'leave'], ['back', 'stay'], ['forward', 'leave'], ['forward', 'stay'],
    ['indexed Back across Past runs', 'leave'], ['indexed Back across Past runs', 'stay'],
  ] as const)('holds browser %s from dirty Settings and handles %s', async (direction, outcome) => {
    window.history.replaceState(null, '', '/?workspace=sources');
    const state = new ExploreState(window);
    try {
      state.commitWorkspace('settings');
      const pastRuns = direction === 'indexed Back across Past runs';
      if (pastRuns) {
        state.openOperationHistory({ operationKind: 'source_sync' });
        state.commitNavigation({ operationRunID: `op2.${'a'.repeat(32)}.exampleRun` });
      } else {
        state.commitWorkspace('files');
        window.history.back();
        await new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }));
      }
      const historyIndex = window.history.state.exploreIndex;
      const historyLength = window.history.length;
      let leave!: () => void;
      state.holdLeave = (next) => { leave = next; return true; };
      if (pastRuns) window.history.go(-3);
      else window.history[direction]();
      await new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }));
      expect(state.current.workspace).toBe('settings');
      await waitFor(() => expect(window.history.state.exploreIndex).toBe(historyIndex));
      await waitFor(() => expect(window.location.search).toBe('?workspace=settings&mode=full_text'));
      expect(state.current.operationHistory).toBe(false);
      expect(window.history.length).toBe(historyLength);
      state.holdLeave = undefined;
      if (outcome === 'leave') {
        leave();
        await new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }));
        expect(state.current.workspace).toBe(direction === 'forward' ? 'files' : 'sources');
        expect(window.location.search).toBe(direction === 'forward' ? '?workspace=files&mode=full_text' : '?workspace=sources&mode=full_text');
        expect(window.history.length).toBe(historyLength);
      } else if (pastRuns) {
        expect(state.current.workspace).toBe('settings');
        window.history.go(-3);
        await waitFor(() => expect(state.current.workspace).toBe('sources'));
      } else {
        window.history[direction === 'back' ? 'forward' : 'back']();
        await waitFor(() => expect(state.current.workspace).toBe(direction === 'back' ? 'files' : 'sources'));
      }
    } finally {
      state.destroy();
    }
  });

  it.each([
    { workspace: 'operations', destination: 'settings', open: true },
    { workspace: 'sources', destination: 'sources', open: false },
    { workspace: 'people', destination: 'relationships', open: false },
    { workspace: 'operations', destination: 'settings', open: false, operationHistory: false },
    { workspace: 'sources', destination: 'sources', open: true, operationHistory: true },
  ])('preserves paused filters for $workspace with Past runs open=$open', ({ workspace, destination, open, ...explicit }) => {
    const filters = { workspace, operationState: 'paused', ...explicit };
    const expected = { workspace: destination, operationState: 'paused', operationHistory: open,
      ...(workspace === 'operations' ? { settingsCategory: 'overview' } : {}) };
    // Main's history entries retain operation filters without a dialog flag.
    const { operationHistory: _, ...legacyDefaults } = defaultExploreURLState;
    const saved = { ...legacyDefaults, ...filters };
    const search = `?workspace=${workspace}`;
    window.history.replaceState({ exploreSearch: search, exploreState: saved }, '', search);
    const state = new ExploreState(window);
    try {
      expect(state.current).toMatchObject(expected);
    } finally {
      state.destroy();
    }
    const handwritten = new URLSearchParams({ explore: JSON.stringify(filters) });
    expect(parseExploreURLState(handwritten.toString())).toMatchObject(expected);
  });
  it('routes legacy Operations links to Settings overview', () => {
    const state = parseExploreURLState(`?explore=${encodeURIComponent(JSON.stringify({ workspace: 'operations', settingsCategory: 'server' }))}`);
    expect(state.workspace).toBe('settings');
    expect(state.settingsCategory).toBe('overview');
  });

  it('drops an impossible Directory date when reading the URL', () => {
    window.history.replaceState(null, '', `/?explore=${encodeURIComponent(JSON.stringify({
      workspace: 'relationships', directoryLastContactAfter: '2026-02-31', directoryLastContactBefore: '2026-03-01'
    }))}`);
    const state = new ExploreState(window);
    try {
      expect(state.current.directoryLastContactAfter).toBe('');
      expect(state.current.directoryLastContactBefore).toBe('2026-03-01');
    } finally {
      state.destroy();
    }
  });

  it('shares an ordinary tab without defaults or another workspace selection', () => {
    const search = serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'everything',
      relationshipTarget: 'cluster:42',
      directoryQuery: 'Alex',
      fileFilenameQuery: 'invoice',
      activeRow: 'message:7',
      scrollAnchor: { key: 'message:7', offset: 10 },
    });

    expect(search).toBe('?workspace=everything&mode=full_text');
    expect(parseExploreURLState(search)).toMatchObject({
      workspace: 'everything', relationshipTarget: null, directoryQuery: '', fileFilenameQuery: '',
    });
  });

  it('restores readable workspace and search-mode parameters with selected filters', () => {
    const search = '?workspace=files&mode=hybrid&explore=' + encodeURIComponent(JSON.stringify({
      schemaVersion: 2,
      query: 'project notes',
      filters: [{ dimension: 'source', values: ['7'] }],
      fileMIMEFamilies: ['pdf'],
    }));
    expect(parseExploreURLState(search)).toMatchObject({
      workspace: 'files', searchMode: 'hybrid', query: 'project notes',
      filters: [{ dimension: 'source', values: ['7'] }], fileMIMEFamilies: ['pdf'],
    });
  });

  it('keeps inactive workspace choices in browser history while sharing only the current view', async () => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);
    state.commitNavigation({ workspace: 'relationships', relationshipTarget: 'cluster:42' });
    state.commitWorkspace('everything');
    expect(window.location.search).toBe('?workspace=everything&mode=full_text');

    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    expect(state.current).toMatchObject({ workspace: 'relationships', relationshipTarget: 'cluster:42' });
    window.history.forward();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    state.commitWorkspace('relationships');
    expect(state.current.relationshipTarget).toBe('cluster:42');
    state.destroy();
  });

  it('opens old review bookmarks in People', () => {
    expect(parseExploreURLState('?explore=' + encodeURIComponent(JSON.stringify({ workspace: 'directory_review', identityState: 'rejected' })))).toMatchObject({ workspace: 'relationships', peopleDuplicates: true, identityState: 'rejected' });
    expect(parseExploreURLState('?explore=' + encodeURIComponent(JSON.stringify({ workspace: 'directory_review', reviewKind: 'fact', directoryPersonID: 7 })))).toMatchObject({ workspace: 'relationships', peopleDuplicates: false, directoryPersonID: 7 });
  });
  it('restores Directory query, filters, and selection', () => {
    const restored = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'relationships',
      directoryQuery: 'alcie',
      directoryContactState: 'active',
      directoryCategory: 'friend',
      directoryOrganization: 'Example Co',
      directoryPrimaryChannel: 'email',
      directoryLastContactAfter: '2026-01-01',
      directoryLastContactBefore: '2026-08-31',
      directorySort: 'last_contact_desc',
      directoryPersonID: 7
    }));

    expect(restored).toMatchObject({
      workspace: 'relationships',
      directoryQuery: 'alcie',
      directoryContactState: 'active',
      directoryCategory: 'friend',
      directoryOrganization: 'Example Co',
      directoryPrimaryChannel: 'email',
      directoryLastContactAfter: '2026-01-01',
      directoryLastContactBefore: '2026-08-31',
      directorySort: 'last_contact_desc',
      directoryPersonID: 7
    });
  });

  it('round-trips normalized Operations filters and an opaque selected run without a cursor', () => {
    const operationRunID = `op2.${'a'.repeat(32)}.syntheticCiphertext_1`;
    const restored = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'everything', operationHistory: true,
      operationLane: 'visual_attachments',
      operationKind: 'visual_embedding',
      operationState: 'partial',
      operationStartedFrom: '2026-08-01T00:00:00Z',
      operationStartedBefore: '2026-09-01T00:00:00.1Z',
      operationRunID,
      operationCursor: 'must-not-survive'
    } as ExploreURLState));

    expect(restored).toMatchObject({
      workspace: 'everything', operationHistory: true,
      operationLane: 'visual_attachments',
      operationKind: 'visual_embedding',
      operationState: 'partial',
      operationStartedFrom: '2026-08-01T00:00:00Z',
      operationStartedBefore: '2026-09-01T00:00:00.1Z',
      operationRunID
    });
    expect(restored).not.toHaveProperty('operationCursor');
  });

  it('round-trips only the live Operations status authority', () => {
    const restored = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState, workspace: 'everything', operationHistory: true, operationStatus: 'getVisualAttachmentStatus'
    }));
    expect(restored.operationStatus).toBe('getVisualAttachmentStatus');
    const invalid = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState, workspace: 'everything', operationHistory: true, operationStatus: 'getCardDAVStatus'
    } as unknown as ExploreURLState));
    expect(invalid.operationStatus).toBe('');
  });

  it('round-trips the Settings category and shares it only from Settings', () => {
    const restored = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState, workspace: 'settings', settingsCategory: 'search'
    }));
    expect(restored.settingsCategory).toBe('search');
    const elsewhere = serializeExploreURLState({
      ...defaultExploreURLState, workspace: 'everything', settingsCategory: 'search'
    });
    expect(elsewhere).not.toContain('settingsCategory');
    for (const [category, expected] of [['<script>', 'overview'], [42, 'overview'], ['', 'overview'], ['Search', 'overview'], ['toString', 'overview']]) {
      expect(parseExploreURLState(serializeExploreURLState({
        ...defaultExploreURLState, workspace: 'settings', settingsCategory: category
      } as unknown as ExploreURLState)).settingsCategory).toBe(expected);
    }
  });

  it.each([
    ['browser', 'browser'],
    ['server', 'advanced'],
    ['archive', 'advanced'],
    ['enrichment', 'people_catalog'],
    ['people', 'people_catalog']
  ])('opens a Settings link for %s in %s', (category, expected) => {
    const details = encodeURIComponent(JSON.stringify({ schemaVersion: 2, settingsCategory: category }));
    expect(parseExploreURLState(`?workspace=settings&explore=${details}`).settingsCategory).toBe(expected);
  });

  it('lets a Settings authority choose its category', () => {
    const restored = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'settings',
      settingsAuthority: 'person_embeddings',
      settingsCategory: 'server'
    }));
    expect(restored.settingsCategory).toBe('search');
  });

  it('restores the Settings category on Back, including one an authority chose', async () => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);
    try {
      state.commitNavigation({ workspace: 'settings', settingsAuthority: 'person_embeddings' });
      state.commitNavigation({ settingsCategory: 'advanced', settingsAuthority: '' });
      expect(state.current.settingsCategory).toBe('advanced');
      const restored = new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
      window.history.back();
      await restored;
      expect(state.current).toMatchObject({
        settingsCategory: 'search', settingsAuthority: 'person_embeddings'
      });
    } finally {
      state.destroy();
    }
  });

  it('round-trips only closed Settings authorities', () => {
    for (const settingsAuthority of ['semantic_search', 'person_embeddings', 'visual_attachments'] as const) {
      const restored = parseExploreURLState(serializeExploreURLState({
        ...defaultExploreURLState,
        workspace: 'settings',
        settingsAuthority
      }));
      expect(restored.settingsAuthority).toBe(settingsAuthority);
    }

    const invalid = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'settings',
      settingsAuthority: 'future_untrusted_authority'
    } as unknown as ExploreURLState));
    expect(invalid.settingsAuthority).toBe('');
  });

  it('opens Settings on Overview for a retired document authority link', () => {
    const restored = parseExploreURLState(`?workspace=settings&explore=${encodeURIComponent(JSON.stringify({
      schemaVersion: 2, settingsAuthority: 'document_index'
    }))}`);
    expect(restored.settingsAuthority).toBe('');
    expect(restored.settingsCategory).toBe('overview');
  });

  it.each([
    ['constructor', 'constructor'],
    ['toString', 'toString'],
    ['__proto__', '__proto__'],
    ['an object', { authority: 'semantic_search' }],
    ['a function', () => 'semantic_search']
  ] as const)('rejects inherited or non-string Settings authority %s', (_description, settingsAuthority) => {
    const restored = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'settings',
      settingsAuthority
    } as unknown as ExploreURLState));

    expect(restored.settingsAuthority).toBe('');
  });

  it('centrally clears a Settings authority on every generic workspace navigation', () => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);
    state.commitNavigation({ workspace: 'settings', settingsAuthority: 'semantic_search' });

    state.commitWorkspace('everything');
    expect(state.current.settingsAuthority).toBe('');

    state.commitNavigation({ workspace: 'settings', settingsAuthority: 'person_embeddings' });
    state.commitWorkspace('settings');
    expect(state.current.settingsAuthority).toBe('');
    state.destroy();
  });

  it('clears malformed, unknown, and lane-incompatible Operations URL values', () => {
    const invalid = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'everything', operationHistory: true,
      operationLane: 'contacts',
      operationKind: 'person_embedding',
      operationState: 'future_state',
      operationStartedFrom: '2026-08-01',
      operationStartedBefore: '2026-09-01T02:00:00+02:00',
      operationRunID: 'not-an-opaque-reference'
    } as unknown as ExploreURLState));

    expect(invalid).toMatchObject({
      workspace: 'everything', operationHistory: true,
      operationLane: 'contacts',
      operationKind: '',
      operationState: '',
      operationStartedFrom: '',
      operationStartedBefore: '',
      operationRunID: null
    });

    const unknownLane = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'everything', operationHistory: true,
      operationLane: 'future_lane',
      operationKind: 'carddav_sync'
    } as unknown as ExploreURLState));
    expect(unknownLane.operationLane).toBe('');
    expect(unknownLane.operationKind).toBe('carddav_sync');
  });

  it('preserves ordered canonical nanosecond Operations bounds without millisecond truncation', () => {
    const restored = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'everything', operationHistory: true,
      operationStartedFrom: '2026-08-01T00:00:00.000000001Z',
      operationStartedBefore: '2026-08-01T00:00:00.000000002Z'
    }));

    expect(restored.operationStartedFrom).toBe('2026-08-01T00:00:00.000000001Z');
    expect(restored.operationStartedBefore).toBe('2026-08-01T00:00:00.000000002Z');
  });

  it('round-trips every primary management workspace through the URL', () => {
    for (const workspace of ['sources', 'deletions'] as const) {
      const parsed = parseExploreURLState(serializeExploreURLState({
        ...defaultExploreURLState,
        workspace
      }));
      expect(parsed.workspace).toBe(workspace);
    }
  });

  it('preserves selected canonical kinds in shared URLs', () => {
    const restored = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      filters: [{ dimension: 'kind', values: ['conversation', 'email'] }],
    }));
    expect(restored.filters).toEqual([{ dimension: 'kind', values: ['conversation', 'email'] }]);
  });

  it('preserves Files filters, layout, and the selected item in shared URLs', () => {
    const state: ExploreURLState = {
      ...defaultExploreURLState,
      workspace: 'files',
      query: 'from:alice quarterly plan',
      searchMode: 'hybrid',
      filters: [
        { dimension: 'message_type', values: ['email'] },
        { dimension: 'after', values: ['2025-01-01'] }
      ],
      groupingChain: ['participant', 'year'],
      presentation: 'files',
      sort: [{ field: 'occurred_at', direction: 'desc' }],
      fileSort: { field: 'filename', direction: 'asc' },
      fileFilenameQuery: 'invoice',
      fileMIMEFamilies: ['pdf', 'image'],
      columns: ['kind', 'people', 'title', 'excerpt', 'time', 'attachments', 'size'],
      columnWidths: { people: 240, title: 360 },
      selectedRow: 'message:42',
      inspectorPinned: true,
      inspectorWidth: 456,
      conversationAnchor: 'message:37'
    };

    expect(parseExploreURLState(serializeExploreURLState(state))).toEqual(state);
  });

  it('sends an Everything-as-Files link to the Files workspace with its context', () => {
    const restored = parseExploreURLState(
      `?workspace=everything&mode=hybrid&explore=${encodeURIComponent(JSON.stringify({
        presentation: 'files', query: 'invoice', filters: [{ dimension: 'source', values: ['7'] }],
        groupingChain: ['year'], columns: ['kind', 'title']
      }))}`
    );
    expect(restored).toMatchObject({
      workspace: 'files', presentation: 'files', searchMode: 'hybrid', query: 'invoice',
      filters: [{ dimension: 'source', values: ['7'] }], groupingChain: ['year'], columns: ['kind', 'title']
    });
  });

  it('shares the Files workspace without repeating its implied presentation', () => {
    const search = serializeExploreURLState({ ...defaultExploreURLState, workspace: 'files', presentation: 'files' });

    expect(search).toBe('?workspace=files&mode=full_text');
    expect(parseExploreURLState(search)).toMatchObject({ workspace: 'files', presentation: 'files' });
  });

  it('keeps Files presentation in the Files workspace', () => {
    const restored = parseExploreURLState(
      `?workspace=files&explore=${encodeURIComponent(JSON.stringify({ presentation: 'table' }))}`
    );
    expect(restored.presentation).toBe('files');
  });

  it('restores Files for an old Everything-as-Files history entry', async () => {
    window.history.replaceState(null, '', '/?workspace=sources');
    const state = new ExploreState(window);
    try {
      window.history.pushState(
        {
          exploreSearch: '?workspace=everything',
          exploreState: { workspace: 'everything', presentation: 'files', query: 'budget' }
        },
        '',
        '/?workspace=everything'
      );
      window.history.pushState(null, '', '/?workspace=sources');
      const restored = new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
      window.history.back();
      await restored;
      expect(state.current).toMatchObject({ workspace: 'files', presentation: 'files', query: 'budget' });
    } finally {
      state.destroy();
    }
  });

  it('keeps a mode-less Everything-as-Files link on the configured default mode', () => {
    window.history.replaceState(null, '', `/?workspace=everything&explore=${encodeURIComponent(
      JSON.stringify({ presentation: 'files', query: 'budget' })
    )}`);
    const state = new ExploreState(window);
    try {
      expect(new URLSearchParams(window.location.search).get('workspace')).toBe('files');
      expect(new URLSearchParams(window.location.search).has('mode')).toBe(false);

      state.setConfiguredDefaultSearchMode('hybrid');

      expect(state.current).toMatchObject({ workspace: 'files', query: 'budget', searchMode: 'hybrid' });
    } finally {
      state.destroy();
    }
  });

  it('keeps a legacy Everything-as-Files link\'s search mode from its explore data', () => {
    window.history.replaceState(null, '', `/?workspace=everything&explore=${encodeURIComponent(
      JSON.stringify({ presentation: 'files', searchMode: 'semantic', query: 'budget' })
    )}`);
    const state = new ExploreState(window);
    try {
      expect(new URLSearchParams(window.location.search).get('mode')).toBe('semantic');
      expect(state.current).toMatchObject({ workspace: 'files', searchMode: 'semantic' });

      state.setConfiguredDefaultSearchMode('hybrid');

      expect(state.current.searchMode).toBe('semantic');
    } finally {
      state.destroy();
    }
  });

  it('restores the active row and scroll anchor from an old Everything-as-Files history entry', async () => {
    window.history.replaceState(null, '', '/?workspace=sources');
    const state = new ExploreState(window);
    try {
      window.history.pushState(
        {
          exploreSearch: '?workspace=everything',
          exploreState: {
            workspace: 'everything', presentation: 'files',
            activeRow: 'attachment:9', scrollAnchor: { key: 'attachment:9', offset: 24 }
          }
        },
        '',
        '/?workspace=everything'
      );
      window.history.pushState(null, '', '/?workspace=sources');
      const back = new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
      window.history.back();
      await back;
      expect(state.current).toMatchObject({
        workspace: 'files', activeRow: 'attachment:9', scrollAnchor: { key: 'attachment:9', offset: 24 }
      });

      const away = new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
      window.history.forward();
      await away;
      expect(state.current.workspace).toBe('sources');
      const forward = new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
      window.history.back();
      await forward;
      expect(state.current).toMatchObject({
        workspace: 'files', activeRow: 'attachment:9', scrollAnchor: { key: 'attachment:9', offset: 24 }
      });
    } finally {
      state.destroy();
    }
  });

  it('leaves Files for Everything without carrying the Files presentation', () => {
    window.history.replaceState(null, '', '/?workspace=files');
    const state = new ExploreState(window);
    try {
      state.commitWorkspace('everything');
      expect(state.current).toMatchObject({ workspace: 'everything', presentation: 'table' });
      state.commitNavigation({ presentation: 'files' });
      expect(state.current).toMatchObject({ workspace: 'files', presentation: 'files' });
    } finally {
      state.destroy();
    }
  });

  it.each([
    ['a canonical tuple', ['42'], ['42', 'archive@example.com', 'sender']],
    ['a leading-zero source and plus-signed identity ID', ['01'], ['+1', 'archive@example.com', 'any']],
    ['an int64 maximum with a padded direction', ['9223372036854775807'], ['+09223372036854775807', 'archive@example.com', ' recipient ']],
    ['a Go-lowercased direction', ['1'], ['1', 'archive@example.com', 'RECİPİENT']],
    ['a source with a leading NEL', ['\u00851'], ['1', 'archive@example.com', 'any']],
    ['a duplicated source', ['1', ' 1'], ['1', 'archive@example.com', 'sender']]
  ])('restores an identity facet tuple from the URL with %s', (_description, sources, identity) => {
    const state: ExploreURLState = {
      ...defaultExploreURLState,
      workspace: 'everything',
      filters: [
        { dimension: 'source', values: sources },
        { dimension: 'identity', values: identity }
      ]
    };

    expect(parseExploreURLState(serializeExploreURLState(state)).filters).toEqual(state.filters);
  });

  it('restores mailing-list filters without dropping unrelated filters', () => {
    const state: ExploreURLState = {
      ...defaultExploreURLState,
      filters: [
        { dimension: 'mailing_list', values: ['<dev@example.test>'] },
        { dimension: 'deletion', values: ['active'] }
      ]
    };

    expect(parseExploreURLState(serializeExploreURLState(state)).filters).toEqual(state.filters);
  });

  it('drops identity when its single parent source changes or is removed', () => {
    const withChangedSource = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      filters: [
        { dimension: 'source', values: ['15'] },
        { dimension: 'identity', values: ['14', 'archive@example.com', 'sender'] }
      ]
    }));
    const withoutSource = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      filters: [{ dimension: 'identity', values: ['14', 'archive@example.com', 'recipient'] }]
    }));

    expect(withChangedSource.filters).toEqual([{ dimension: 'source', values: ['15'] }]);
    expect(withoutSource.filters).toEqual([]);
  });

  it.each([
    [
      'a nonnumeric parent source',
      [
        { dimension: 'source', values: ['abc'] },
        { dimension: 'identity', values: ['abc', 'archive@example.com', 'sender'] }
      ]
    ],
    [
      'an empty identifier',
      [
        { dimension: 'source', values: ['14'] },
        { dimension: 'identity', values: ['14', '', 'recipient'] }
      ]
    ],
    [
      'an invalid direction',
      [
        { dimension: 'source', values: ['14'] },
        { dimension: 'identity', values: ['14', 'archive@example.com', 'sideways'] }
      ]
    ],
    [
      'duplicate identity filters',
      [
        { dimension: 'source', values: ['14'] },
        { dimension: 'identity', values: ['14', 'first@example.com', 'any'] },
        { dimension: 'identity', values: ['14', 'second@example.com', 'sender'] }
      ]
    ],
    [
      'a zero source ID',
      [
        { dimension: 'source', values: ['0'] },
        { dimension: 'identity', values: ['0', 'archive@example.com', 'any'] }
      ]
    ],
    [
      'a negative source ID',
      [
        { dimension: 'source', values: ['-1'] },
        { dimension: 'identity', values: ['-1', 'archive@example.com', 'any'] }
      ]
    ],
    [
      'an int64 overflow ID',
      [
        { dimension: 'source', values: ['9223372036854775808'] },
        { dimension: 'identity', values: ['9223372036854775808', 'archive@example.com', 'any'] }
      ]
    ],
    [
      'IDs that collide after number rounding',
      [
        { dimension: 'source', values: ['9007199254740992'] },
        { dimension: 'identity', values: ['9007199254740993', 'archive@example.com', 'any'] }
      ]
    ]
  ])('drops identity URL state with %s', (_description, malformedFilters) => {
    const restored = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      filters: malformedFilters
    } as ExploreURLState));

    expect(restored.filters.some((filter) => filter.dimension === 'identity')).toBe(false);
  });

  it('normalizes legacy unpinned inspector states to pinned', () => {
    const parsed = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      inspectorPinned: false
    }));
    expect(parsed.inspectorPinned).toBe(true);
  });

  it('restores legacy People and Domains targets as relationships without treating display labels as identity', () => {
    for (const [workspace, target] of [['people', 'person:42'], ['domains', 'domain:example.com']] as const) {
      const restored = parseExploreURLState(serializeExploreURLState({
        ...defaultExploreURLState,
        workspace,
        identityQuery: 'Shared Name',
        analysisTarget: target,
        selectedIdentifier: workspace === 'people' ? 'phone:+15550100001' : null
      } as unknown as ExploreURLState));

      expect(restored.workspace).toBe('relationships');
      expect(restored.relationshipFacet).toBe(workspace);
      expect(restored.relationshipTarget).toBe(workspace === 'people' ? 'cluster:42' : target);
      expect(restored.identityQuery).toBe('Shared Name');
      expect(restored.analysisTarget).toBe(target);
      expect(restored.selectedIdentifier).toBe(workspace === 'people' ? 'phone:+15550100001' : null);
    }
  });

  it('migrates supported version-one URLs before Files controls are edited', () => {
    const legacy = new URLSearchParams({
      explore: JSON.stringify({ ...defaultExploreURLState, schemaVersion: 1, workspace: 'files' })
    });
    const restored = parseExploreURLState(`?${legacy}`);
    expect(restored.schemaVersion).toBe(2);
    expect(serializeExploreURLState({ ...restored, fileFilenameQuery: 'invoice', fileMIMEFamilies: ['pdf'] }))
      .toContain('explore=');
    expect(parseExploreURLState(serializeExploreURLState({
      ...restored, fileFilenameQuery: 'invoice', fileMIMEFamilies: ['pdf']
    }))).toMatchObject({ schemaVersion: 2, fileFilenameQuery: 'invoice', fileMIMEFamilies: ['pdf'] });
  });

  it('preserves unknown future fields while dropping session selection', () => {
    const future = {
      ...defaultExploreURLState,
      schemaVersion: 2,
      futureLayout: { density: 'compact' },
      selection: { mode: 'explicit', rowKeys: ['message:42'] }
    } as unknown as ExploreURLState;

    const restored = parseExploreURLState(serializeExploreURLState(future));

    expect(restored).toMatchObject({ schemaVersion: 2, futureLayout: { density: 'compact' } });
    expect(restored).not.toHaveProperty('selection');
  });

  it('preserves unrelated URL parameters while replacing the exploration envelope', () => {
    const serialized = serializeExploreURLState(
      { ...defaultExploreURLState, query: 'quarterly' },
      '?feature=preview&source=desktop&explore=obsolete'
    );
    const parameters = new URLSearchParams(serialized);

    expect(parameters.get('feature')).toBe('preview');
    expect(parameters.get('source')).toBe('desktop');
    expect(parseExploreURLState(serialized).query).toBe('quarterly');
  });

  it('uses independent defaults for absent and malformed state', () => {
    const absent = parseExploreURLState('');
    const malformed = parseExploreURLState('?explore=%7Bbad-json');
    absent.columns.push('size');
    absent.columnWidths.people = 100;

    expect(malformed).toEqual(defaultExploreURLState);
    expect(absent.columns).not.toBe(defaultExploreURLState.columns);
    expect(absent.columnWidths).not.toBe(defaultExploreURLState.columnWidths);
  });

  it('rejects malformed file-specific filters without changing canonical search', () => {
    const restored = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      query: 'canonical terms',
      fileFilenameQuery: 42,
      fileMIMEFamilies: ['pdf', 'bogus']
    } as unknown as ExploreURLState));

    expect(restored.query).toBe('canonical terms');
    expect(restored.fileFilenameQuery).toBe('');
    expect(restored.fileMIMEFamilies).toEqual([]);
  });

  it('normalizes restorable person gallery controls into stable finite values', () => {
    const restored = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'relationships',
      personFilePresentation: 'media',
      personFileDirections: ['group', 'from_person', 'group']
    }));
    expect(restored.personFilePresentation).toBe('media');
    expect(restored.personFileDirections).toEqual(['from_person', 'group']);

    const malformed = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'relationships',
      personFilePresentation: 'cards',
      personFileDirections: ['bogus']
    } as unknown as ExploreURLState));
    expect(malformed.personFilePresentation).toBe('files');
    expect(malformed.personFileDirections).toEqual(['from_person']);
  });

  it.each(['attachment:0', 'recording:abc'])('drops malformed namespaced selection %s', (selectedRow) => {
    const restored = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'relationships',
      selectedRow
    }));

    expect(restored.selectedRow).toBeNull();
  });
});

describe('relationships workspace state', () => {
  it('normalizes legacy people/domains workspaces to relationships facets', () => {
    const fromPeople = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'people',
      analysisTarget: 'person:12'
    } as unknown as ExploreURLState));
    expect(fromPeople.workspace).toBe('relationships');
    expect(fromPeople.relationshipFacet).toBe('people');
    expect(fromPeople.relationshipTarget).toBe('cluster:12');

    const fromDomains = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'domains',
      analysisTarget: 'domain:example.com'
    } as unknown as ExploreURLState));
    expect(fromDomains.workspace).toBe('relationships');
    expect(fromDomains.relationshipFacet).toBe('domains');
    expect(fromDomains.relationshipTarget).toBe('domain:example.com');

    const withoutTarget = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'people',
      analysisTarget: null
    } as unknown as ExploreURLState));
    expect(withoutTarget.workspace).toBe('relationships');
    expect(withoutTarget.relationshipFacet).toBe('people');
    expect(withoutTarget.relationshipTarget).toBeNull();
  });

  it('defaults workspace to Messages', () => {
    expect(defaultExploreURLState.workspace).toBe('everything');
    const restored = parseExploreURLState(`?explore=${encodeURIComponent('{}')}`);
    expect(restored.workspace).toBe('everything');
    expect(restored.relationshipFacet).toBe('people');
    expect(restored.relationshipTarget).toBeNull();
    expect(restored.relationshipShowAll).toBe(false);
    expect(restored.relationshipFiles).toBe(false);
  });

  it('round-trips relationship fields through serialize/parse', () => {
    const state: ExploreURLState = {
      ...defaultExploreURLState,
      workspace: 'relationships',
      relationshipFacet: 'domains',
      relationshipTarget: 'domain:example.com',
      relationshipShowAll: true,
      relationshipFiles: true,
      relationshipSaved: true,
      relationshipSort: 'recent'
    };

    expect(parseExploreURLState(serializeExploreURLState(state))).toMatchObject({
      workspace: 'relationships',
      relationshipFacet: 'domains',
      relationshipTarget: 'domain:example.com',
      relationshipShowAll: true,
      relationshipFiles: true,
      relationshipSaved: true,
      relationshipSort: 'recent'
    });
  });

  it.each([
    { entry: 'search', previous: { workspace: 'everything', query: 'quarterly plan' }, cleared: { workspace: 'relationships', query: '' } },
    { entry: 'Possible duplicates', previous: { workspace: 'relationships', peopleDuplicates: true }, cleared: { workspace: 'relationships', peopleDuplicates: false } },
  ] as const)('commitWorkspace(relationships) clears carried $entry and Back restores it', async ({ entry, previous, cleared }) => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);
    state.commitNavigation(previous);
    state.commitWorkspace('relationships');
    expect(state.current).toMatchObject(cleared);
    if (entry === 'search') {
      expect(state.predicate()).not.toHaveProperty('query');
      expect(state.predicate()).not.toHaveProperty('search_mode');
      expect(parseExploreURLState(window.location.search).query).toBe('');
    }
    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    expect(state.current).toMatchObject(previous);
    state.destroy();
  });

  it('rejects invalid facet/target shapes', () => {
    const restored = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'relationships',
      relationshipFacet: 'x',
      relationshipTarget: 'garbage'
    } as unknown as ExploreURLState));

    expect(restored.relationshipFacet).toBe('people');
    expect(restored.relationshipTarget).toBeNull();

    const validCluster = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'relationships',
      relationshipTarget: 'cluster:12'
    } as unknown as ExploreURLState));
    expect(validCluster.relationshipTarget).toBe('cluster:12');

    const invalidCluster = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'relationships',
      relationshipTarget: 'cluster:abc'
    } as unknown as ExploreURLState));
    expect(invalidCluster.relationshipTarget).toBeNull();

    const validDomain = parseExploreURLState(serializeExploreURLState({
      ...defaultExploreURLState,
      workspace: 'relationships',
      relationshipTarget: 'domain:example.com'
    } as unknown as ExploreURLState));
    expect(validDomain.relationshipTarget).toBe('domain:example.com');
  });
});

describe('ExploreState history ownership', () => {

  it('restores a legacy Directory history snapshot to Saved People after Domains', async () => {
    const search = '?workspace=directory';
    window.history.replaceState({
      exploreSearch: search,
      exploreState: {
        ...defaultExploreURLState,
        workspace: 'directory',
        relationshipFacet: 'domains',
        directoryQuery: 'alice',
        directoryCategory: 'friend',
        directoryPersonID: 7
      }
    }, '', search);
    const state = new ExploreState(window);
    try {
      state.commitRestorableNavigation({ workspace: 'relationships', relationshipFacet: 'domains', relationshipTarget: 'domain:example.com', directoryQuery: 'bob', directoryPersonID: 9 });
      window.history.back();
      await new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }));
      expect(state.current).toMatchObject({
        workspace: 'relationships',
        relationshipFacet: 'people',
        relationshipSaved: true,
        directoryQuery: 'alice',
        directoryCategory: 'friend',
        directoryPersonID: 7
      });
      window.history.forward();
      await new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }));
      expect(state.current).toMatchObject({
        workspace: 'relationships',
        relationshipFacet: 'domains',
        relationshipTarget: 'domain:example.com',
        directoryQuery: 'bob',
        directoryCategory: 'friend',
        directoryPersonID: 9
      });
    } finally {
      state.destroy();
    }
  });

  it('uses remembered mode only when the URL has no explicit mode and remembers user changes', () => {
    searchModePreference.set('semantic');
    window.history.replaceState(null, '', '/');
    const remembered = new ExploreState(window);
    expect(remembered.current.searchMode).toBe('semantic');
    remembered.replaceSearchDraft('', 'hybrid');
    expect(localStorage.getItem(SEARCH_MODE_PREFERENCE_KEY)).toBe('hybrid');
    remembered.destroy();

    window.history.replaceState(null, '', serializeExploreURLState({
      ...defaultExploreURLState, searchMode: 'full_text'
    }));
    const explicit = new ExploreState(window);
    expect(explicit.current.searchMode).toBe('full_text');
    explicit.destroy();
  });

  it('keeps the chosen mode when storage is full and a mode-less view opens', () => {
    searchModePreference.set('semantic');
    const setItem = vi.spyOn(localStorage, 'setItem').mockImplementation(() => { throw new DOMException('full', 'QuotaExceededError'); });
    try {
      window.history.replaceState(null, '', '/');
      const first = new ExploreState(window);
      expect(first.current.searchMode).toBe('semantic');
      first.replaceSearchDraft('', 'hybrid');
      first.destroy();
      window.history.replaceState(null, '', '/');
      const reopened = new ExploreState(window);
      expect(reopened.current.searchMode).toBe('hybrid');
      expect(localStorage.getItem(SEARCH_MODE_PREFERENCE_KEY)).toBe('semantic');
      reopened.destroy();
    } finally {
      setItem.mockRestore();
    }
  });

  it('keeps the remembered mode when a search follows an applied fallback', () => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);
    state.commitSearchIn('everything', 'orchard', 'hybrid');
    state.applySearchMode('full_text');
    expect(window.location.search).toContain('mode=hybrid');
    state.commitSearchIn('everything', 'pear', state.current.searchMode);
    state.replaceSearchDraft('plum', 'full_text');
    state.commitSearch('plum', 'full_text');
    expect(localStorage.getItem(SEARCH_MODE_PREFERENCE_KEY)).toBe('hybrid');
    state.destroy();
    localStorage.removeItem(SEARCH_MODE_PREFERENCE_KEY);
  });

  it('commits a search into another workspace as one history entry', () => {
    window.history.replaceState(null, '', '/?workspace=sources&mode=full_text');
    const state = new ExploreState(window);
    const before = window.history.length;

    state.commitSearchIn('everything', 'quarterly report', 'hybrid');

    expect(window.history.length).toBe(before + 1);
    expect(state.current.workspace).toBe('everything');
    expect(state.current.query).toBe('quarterly report');
    expect(state.current.searchMode).toBe('hybrid');
    expect(state.current.selectedRow).toBeNull();
    expect(localStorage.getItem(SEARCH_MODE_PREFERENCE_KEY)).toBe('hybrid');
    state.destroy();
  });

  it('adopts the configured default mode when URL and saved preference are silent', () => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);
    expect(state.current.searchMode).toBe('full_text');

    state.setConfiguredDefaultSearchMode('semantic');

    expect(state.current.searchMode).toBe('semantic');
    state.commitNavigation({ selectedRow: 'message:1' });
    expect(parseExploreURLState(window.location.search).searchMode).toBe('semantic');
    state.destroy();
  });

  it('keeps a saved browser preference over the configured default', () => {
    searchModePreference.set('full_text');
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);

    state.setConfiguredDefaultSearchMode('semantic');

    expect(state.current.searchMode).toBe('full_text');
    state.destroy();
  });

  it('keeps an explicit URL mode over the configured default', () => {
    window.history.replaceState(null, '', serializeExploreURLState({
      ...defaultExploreURLState, searchMode: 'hybrid'
    }));
    const state = new ExploreState(window);

    state.setConfiguredDefaultSearchMode('semantic');

    expect(state.current.searchMode).toBe('hybrid');
    state.destroy();
  });

  it('does not clobber an in-session explicit mode choice when the configured default arrives late', () => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);
    state.replaceSearchDraft('quarterly plan', 'hybrid');

    state.setConfiguredDefaultSearchMode('semantic');

    expect(state.current.searchMode).toBe('hybrid');
    state.destroy();
  });

  it('advances restoration epochs only for initial URL ownership and archive popstate', () => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);
    const initialEpoch = state.restorationEpoch;
    expect(state.peekRestorationEpoch()).toBe(initialEpoch);

    state.replaceTransient({ columns: ['kind', 'title'] });
    expect(state.peekRestorationEpoch()).toBe(initialEpoch);
    state.replaceTransient({ query: 'draft' });
    expect(state.peekRestorationEpoch()).toBeUndefined();
    state.commitSearch('committed', 'full_text');
    expect(state.restorationEpoch).toBe(initialEpoch);

    window.history.replaceState(null, '', '/');
    window.dispatchEvent(new PopStateEvent('popstate'));
    expect(state.restorationEpoch).toBe(initialEpoch + 1);
    expect(state.peekRestorationEpoch()).toBe(initialEpoch + 1);
    state.acknowledgeRestoration(initialEpoch);
    expect(state.peekRestorationEpoch()).toBe(initialEpoch + 1);
    state.acknowledgeRestoration(initialEpoch + 1);
    expect(state.peekRestorationEpoch()).toBeUndefined();
    state.destroy();
  });

  it('can explicitly arm restoration for programmatic cross-workspace navigation', () => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);
    state.acknowledgeRestoration(state.restorationEpoch);

    state.commitRestorableNavigation({ workspace: 'everything', selectedRow: 'message:901' });

    expect(state.current.workspace).toBe('everything');
    expect(state.current.selectedRow).toBe('message:901');
    expect(state.peekRestorationEpoch()).toBe(state.restorationEpoch);
    state.destroy();
  });

  it('omits the search pair from the server predicate until a query exists', () => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);

    expect(state.predicate()).not.toHaveProperty('query');
    expect(state.predicate()).not.toHaveProperty('search_mode');
    state.replaceTransient({ query: 'roadmap' });
    expect(state.predicate()).toMatchObject({ query: 'roadmap', search_mode: 'full_text' });
    state.destroy();
  });

  it('keeps transient typing and resizing in the current entry while committing navigation state', () => {
    window.history.replaceState(null, '', '/?');
    const state = new ExploreState(window);

    state.replaceTransient({ query: 'quarter', columnWidths: { title: 420 } });
    state.commitSearch('quarter', 'semantic');
    state.commitNavigation({ groupingChain: ['source'], selectedRow: 'message:2' });

    expect(state.current.searchMode).toBe('semantic');
    expect(state.current.groupingChain).toEqual(['source']);
    expect(state.current.selectedRow).toBe('message:2');
    expect(parseExploreURLState(window.location.search)).toMatchObject({
      query: 'quarter',
      searchMode: 'semantic',
      groupingChain: ['source'],
      selectedRow: 'message:2'
    });
    state.destroy();
  });

  it('replaces committed navigation without creating another history entry', async () => {
    window.history.replaceState(null, '', '/?feature=preview');
    const state = new ExploreState(window);
    state.commitNavigation({ selectedRow: 'message:1', conversationAnchor: '1' });
    const preReplaceLength = window.history.length;

    const replace = (state as ExploreState & {
      replaceCommittedNavigation?: (patch: Partial<ExploreURLState>) => void
    }).replaceCommittedNavigation;
    if (!replace) {
      state.destroy();
      throw new Error('replaceCommittedNavigation is missing');
    }
    replace.call(state, { conversationAnchor: '2' });

    expect(window.history.length).toBe(preReplaceLength);
    expect(state.current.conversationAnchor).toBe('2');
    expect(parseExploreURLState(window.location.search).conversationAnchor).toBe('2');
    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    expect(state.current.conversationAnchor).toBeNull();
    state.destroy();
  });

  it('commits a filename draft by replacement so the next push retains a byte-identical prior entry', async () => {
    window.history.replaceState(null, '', '/?feature=files');
    const state = new ExploreState(window);
    state.commitWorkspace('files');
    const beforeTypingLength = window.history.length;
    const replace = (state as ExploreState & {
      replaceCommittedDraft?: (patch: Partial<ExploreURLState>) => void
    }).replaceCommittedDraft;
    if (!replace) {
      state.destroy();
      throw new Error('replaceCommittedDraft is missing');
    }

    replace.call(state, {
      fileFilenameQuery: 'inv', activeRow: null, selectedRow: null, scrollAnchor: null
    });
    replace.call(state, {
      fileFilenameQuery: 'invoice', activeRow: null, selectedRow: null, scrollAnchor: null
    });
    const filteredURL = `${window.location.pathname}${window.location.search}${window.location.hash}`;
    expect(window.history.length).toBe(beforeTypingLength);
    state.commitNavigation({ selectedRow: 'file:9' });
    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));

    expect(`${window.location.pathname}${window.location.search}${window.location.hash}`).toBe(filteredURL);
    expect(state.current.fileFilenameQuery).toBe('invoice');
    expect(state.current.selectedRow).toBeNull();
    state.destroy();
  });

  it('preserves search prior-focus restoration across committed filename draft replacement', async () => {
    window.history.replaceState(null, '', '/?feature=files');
    const state = new ExploreState(window);
    state.commitWorkspace('files');
    state.replaceCommittedNavigation({ query: 'committed', searchMode: 'full_text' });
    state.replaceTransient({ activeRow: 'file:4' });
    state.replaceSearchDraft('draft', 'full_text');
    state.replaceCommittedDraft({ fileFilenameQuery: 'invoice' });
    state.commitSearch('draft', 'full_text');
    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));

    expect(state.current.fileFilenameQuery).toBe('invoice');
    expect(state.current.activeRow).toBe('file:4');
    expect(state.current.query).toBe('committed');
    state.destroy();
  });

  it('clears conversation authority when selection or search context changes', () => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);
    state.commitNavigation({ selectedRow: 'message:1', conversationAnchor: '1' });
    state.commitNavigation({ selectedRow: 'message:2' });
    expect(state.current.conversationAnchor).toBeNull();
    state.commitNavigation({ conversationAnchor: '2' });
    state.commitNavigation({ selectedRow: null });
    expect(state.current.conversationAnchor).toBeNull();
    state.commitNavigation({ selectedRow: 'message:3', conversationAnchor: '3' });
    state.commitSearch('new context', 'full_text');
    expect(state.current.conversationAnchor).toBeNull();
    state.destroy();
  });

  it('keeps ordered nested groups distinct from filters and semantic search', () => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);

    state.commitGrouping('participant');
    state.commitGrouping('year');
    state.commitSearch('pasta', 'semantic');
    state.commitNavigation({ filters: [{ dimension: 'domain', values: ['example.com'] }] });

    expect(state.current).toMatchObject({
      query: 'pasta',
      searchMode: 'semantic',
      groupingChain: ['participant', 'year'],
      filters: [{ dimension: 'domain', values: ['example.com'] }]
    });
    expect(state.predicate()).toMatchObject({
      query: 'pasta',
      search_mode: 'semantic',
      grouping: ['participant', 'year'],
      filters: [{ dimension: 'domain', values: ['example.com'] }]
    });
    expect(parseExploreURLState(window.location.search)).toMatchObject({
      groupingChain: ['participant', 'year'],
      filters: [{ dimension: 'domain', values: ['example.com'] }]
    });
    state.destroy();
  });

  it('appends domain to type and source to time in catalog order without duplicates', () => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);

    state.commitGrouping('domain');
    state.commitGrouping('message_type');
    state.commitGrouping('domain');
    expect(state.current.groupingChain).toEqual(['domain', 'message_type']);

    state.commitGrouping('kind');
    expect(state.current.groupingChain).toEqual(['domain', 'message_type', 'kind']);

    state.commitNavigation({ groupingChain: [] });
    state.commitGrouping('source');
    state.commitGrouping('month');
    expect(state.current.groupingChain).toEqual(['source', 'month']);
    state.destroy();
  });

  it('uses a history entry for ungroup so browser Back restores the nested chain', async () => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);
    state.commitNavigation({ groupingChain: ['participant', 'year'] });

    state.commitUngroup();
    expect(state.current.groupingChain).toEqual(['participant']);

    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    expect(state.current.groupingChain).toEqual(['participant', 'year']);
    state.destroy();
  });

  it('restores row, scroll, inspector, grouping, and mode on popstate', async () => {
    const state = new ExploreState(window);
    const restored: ExploreURLState = {
      ...defaultExploreURLState,
      selectedRow: 'conversation:9',
      scrollAnchor: { key: 'conversation:7', offset: 8 },
      inspectorPinned: true,
      inspectorWidth: 512,
      groupingChain: ['source', 'month'],
      searchMode: 'hybrid',
      activeRow: 'conversation:8'
    };
    state.commitNavigation(restored);
    state.commitWorkspace('settings');
    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));

    expect(state.current).toMatchObject(restored);
    state.destroy();
  });

  it('retains only matching archive ownership across replacements and on the prior nested-push entry', async () => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);
    state.commitNavigation({ selectedRow: 'group:domain:exact.example' });
    state.commitRestorableNavigation({ selectedRow: 'archive-meeting:42' });
    const owned = { msgvaultArchivedMeeting: { id: 42, returnSelectedRow: 'group:domain:exact.example' } };
    window.history.replaceState({ ...owned, unrelated: 'do not retain' }, '', window.location.href);
    state.replaceCommittedNavigation({ conversationAnchor: '43' });
    expect(window.history.state).toMatchObject(owned);
    expect(window.history.state).not.toHaveProperty('unrelated');
    state.replaceTransient({ activeRow: 'message:9', scrollAnchor: { key: 'message:9', offset: 12 } });
    expect(window.history.state).toMatchObject(owned);
    expect(window.history.state).not.toHaveProperty('unrelated');
    state.commitRestorableNavigation({ selectedRow: 'archive-meeting:43', conversationAnchor: null });
    expect(window.history.state).not.toHaveProperty('msgvaultArchivedMeeting');
    const back = new Promise<void>((resolve) => window.addEventListener('popstate', () => resolve(), { once: true }));
    window.history.back(); await back;
    expect(window.history.state).toMatchObject(owned);
    expect(window.history.state).not.toHaveProperty('unrelated');
    expect(state.current).toMatchObject({ selectedRow: 'archive-meeting:42', conversationAnchor: '43',
      activeRow: 'message:9', scrollAnchor: { key: 'message:9', offset: 12 } });
    state.replaceCommittedNavigation({ selectedRow: 'group:domain:exact.example' });
    expect(window.history.state).not.toHaveProperty('msgvaultArchivedMeeting');
    state.destroy();
  });

  it.each([
    { id: 43, returnSelectedRow: 'group:domain:exact.example' },
    { id: '42', returnSelectedRow: null },
    { id: 42, returnSelectedRow: 7 },
    { id: 42 },
    null
  ])('does not retain invalid archive history ownership %j', (marker) => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);
    state.commitRestorableNavigation({ selectedRow: 'archive-meeting:42' });
    window.history.replaceState({ msgvaultArchivedMeeting: marker }, '', window.location.href);
    state.replaceTransient({ activeRow: 'message:9' });
    expect(window.history.state).not.toHaveProperty('msgvaultArchivedMeeting');
    state.destroy();
  });

  it('restores the previous committed search after transient typing is committed', async () => {
    window.history.replaceState(null, '', '/?feature=preview');
    const state = new ExploreState(window);
    state.commitSearch('alpha', 'full_text');
    state.replaceTransient({ query: 'beta draft' });
    state.commitSearch('beta', 'semantic');

    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));

    expect(state.current.query).toBe('alpha');
    expect(state.current.searchMode).toBe('full_text');
    expect(new URLSearchParams(window.location.search).get('feature')).toBe('preview');
    state.destroy();
  });

  it('merges the latest transient layout and focus into the prior committed history entry', async () => {
    window.history.replaceState(null, '', '/?feature=preview');
    const state = new ExploreState(window);
    state.commitSearch('alpha', 'full_text');
    state.replaceTransient({
      columns: ['kind', 'title', 'time'],
      columnWidths: { title: 432 },
      activeRow: 'message:4888',
      scrollAnchor: { key: 'message:4880', offset: 17 }
    });
    state.replaceSearchDraft('beta draft', 'semantic');
    expect(state.current.activeRow).toBeNull();
    expect(state.current.scrollAnchor).toBeNull();
    state.commitSearch('beta', 'semantic');

    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));

    expect(state.current).toMatchObject({
      query: 'alpha',
      searchMode: 'full_text',
      columns: ['kind', 'title', 'time'],
      columnWidths: { title: 432 },
      activeRow: 'message:4888',
      scrollAnchor: { key: 'message:4880', offset: 17 }
    });
    state.destroy();
  });

  it.each([
    ['opening a row', (state: ExploreState) => state.commitNavigation({ selectedRow: 'message:beta' })],
    ['drilling a group', (state: ExploreState) => state.commitNavigation({
      filters: [{ dimension: 'source', values: ['7'] }],
      groupingChain: [],
      selectedRow: 'group:source:7'
    })],
    ['switching workspace', (state: ExploreState) => state.commitWorkspace('settings')]
  ] as const)('applies a pending search-draft snapshot when %s is the next push', async (_name, push) => {
    window.history.replaceState(null, '', '/?feature=preview');
    const state = new ExploreState(window);
    state.commitSearch('alpha', 'full_text');
    state.replaceTransient({
      columns: ['kind', 'title', 'time'],
      columnWidths: { title: 432 },
      activeRow: 'message:4888',
      scrollAnchor: { key: 'message:4880', offset: 17 }
    });
    state.replaceSearchDraft('beta draft', 'semantic');

    push(state);
    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));

    expect(state.current).toMatchObject({
      workspace: 'everything',
      query: 'alpha',
      searchMode: 'full_text',
      columns: ['kind', 'title', 'time'],
      columnWidths: { title: 432 },
      activeRow: 'message:4888',
      scrollAnchor: { key: 'message:4880', offset: 17 }
    });
    state.destroy();
  });

  it('consumes the draft snapshot once while retaining each later entry focus', async () => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);
    state.commitSearch('alpha', 'full_text');
    state.replaceTransient({
      columns: ['kind', 'title', 'time'],
      activeRow: 'message:4888',
      scrollAnchor: { key: 'message:4880', offset: 17 }
    });
    state.replaceSearchDraft('beta draft', 'semantic');
    state.commitNavigation({ selectedRow: 'message:beta' });
    state.replaceTransient({
      activeRow: 'message:beta',
      scrollAnchor: { key: 'message:beta', offset: 9 }
    });
    state.commitWorkspace('settings');

    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    expect(state.current).toMatchObject({
      query: 'beta draft',
      activeRow: 'message:beta',
      scrollAnchor: { key: 'message:beta', offset: 9 }
    });

    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    expect(state.current).toMatchObject({
      query: 'alpha',
      activeRow: 'message:4888',
      scrollAnchor: { key: 'message:4880', offset: 17 }
    });
    state.destroy();
  });

  it('keeps the original snapshot through draft replacement and cancels it on popstate', async () => {
    window.history.replaceState(null, '', '/');
    const state = new ExploreState(window);
    state.commitSearch('alpha', 'full_text');
    state.replaceTransient({
      activeRow: 'message:alpha',
      scrollAnchor: { key: 'message:alpha', offset: 4 }
    });
    state.replaceSearchDraft('beta draft', 'semantic');
    state.replaceTransient({
      activeRow: 'message:beta',
      scrollAnchor: { key: 'message:beta', offset: 8 }
    });
    state.replaceSearchDraft('gamma draft', 'hybrid');
    state.commitNavigation({ selectedRow: 'message:gamma' });

    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    expect(state.current).toMatchObject({
      query: 'alpha',
      activeRow: 'message:alpha',
      scrollAnchor: { key: 'message:alpha', offset: 4 }
    });

    const replacement = {
      ...defaultExploreURLState,
      query: 'replacement'
    };
    window.history.replaceState(null, '', serializeExploreURLState(replacement));
    window.dispatchEvent(new PopStateEvent('popstate'));
    state.commitNavigation({ selectedRow: 'message:next' });
    window.history.back();
    await new Promise((resolve) => window.addEventListener('popstate', resolve, { once: true }));
    expect(state.current).toMatchObject(replacement);
    state.destroy();
  });
});

describe('all-matching result authority', () => {
  const baseResult = {
    rows: [],
    totalCount: 8,
    cacheRevision: 'cache-3',
    searchProvenance: {},
    candidatePoolSaturated: false
  };
  const authorityCases: Array<[
    ExplorePredicate,
    SearchProvenance,
    string | undefined,
    boolean
  ]> = [
    [{ filters: [], presentation: 'table' }, {}, undefined, true],
    [{ query: 'alpha', search_mode: 'full_text' }, { lexical_index_revision: 'fts-2' }, undefined, true],
    [{ query: 'alpha', search_mode: 'semantic' }, { vector_generation: 4 }, 'snapshot-2', true],
    [{ query: 'alpha', search_mode: 'hybrid' }, { lexical_index_revision: 'fts-2', vector_generation: 4 }, 'snapshot-2', true],
    [{ query: 'alpha', search_mode: 'full_text' }, {}, undefined, false],
    [{ query: 'alpha', search_mode: 'semantic' }, { lexical_index_revision: 'fts-2' }, 'snapshot-2', false],
    [{ query: 'alpha', search_mode: 'hybrid' }, { vector_generation: 4 }, 'snapshot-2', false]
  ];

  it.each(authorityCases)('validates mode-specific search provenance for %o', (predicate, provenance, snapshot, valid) => {
    const selection = createAllMatchingSelection(
      predicate,
      { ...baseResult, searchProvenance: provenance, ...(snapshot ? { candidateSnapshotId: snapshot } : {}) },
      7
    );

    expect(Boolean(selection)).toBe(valid);
    if (selection) {
      expect(selection.predicateFingerprint).toBe(predicateFingerprint(predicate));
      expect(selection.resultGeneration).toBe(7);
    }
  });

  it('does not mint exact all-matching authority from a capped candidate pool', () => {
    expect(createAllMatchingSelection(
      { query: 'alpha', search_mode: 'full_text' },
      { ...baseResult, candidatePoolSaturated: true, searchProvenance: { lexical_index_revision: 'fts-2' } },
      7
    )).toBeUndefined();
  });
});

describe('session-owned exploration selection', () => {
  it('supports explicit toggle and inclusive shift range by stable row key', () => {
    const selection = new ExploreSelectionState();
    const keys = ['message:1', 'message:2', 'message:3', 'message:4'];

    selection.toggle(keys[0]!, 0, keys);
    selection.toggle(keys[3]!, 3, keys, true);

    expect(selection.selectedKeys(keys)).toEqual(keys);
  });

  it('anchors a visible selection range to its first stable key after reorder', () => {
    const selection = new ExploreSelectionState();
    selection.selectVisible(['message:2', 'message:3']);

    selection.toggle('message:4', 2, ['message:1', 'message:2', 'message:4', 'message:3'], true);

    expect(selection.selectedKeys(['message:1', 'message:2', 'message:3', 'message:4']))
      .toEqual(['message:2', 'message:3', 'message:4']);
  });

  it('retains the complete all-matching predicate, exclusions, and revisions', () => {
    const allMatching: ExploreSelection = {
      mode: 'all_matching',
      predicate: {
        query: 'roadmap',
        search_mode: 'hybrid',
        filters: [{ dimension: 'source', values: ['7'] }],
        grouping: ['participant'],
        presentation: 'table',
        sort: [{ field: 'occurred_at', direction: 'desc' }]
      },
      exclusions: [],
      cacheRevision: 'cache-12',
      searchProvenance: { lexical_index_revision: 'fts-4', vector_generation: 8 },
      candidateSnapshotId: 'snapshot-3',
      predicateFingerprint: predicateFingerprint({
        query: 'roadmap',
        search_mode: 'hybrid',
        filters: [{ dimension: 'source', values: ['7'] }],
        grouping: ['participant'],
        presentation: 'table',
        sort: [{ field: 'occurred_at', direction: 'desc' }]
      }),
      resultGeneration: 3
    };
    const selection = new ExploreSelectionState();

    selection.selectAllMatching(allMatching);
    selection.toggle('message:9', 0, ['message:9']);

    expect(selection.snapshot()).toEqual({ ...allMatching, exclusions: ['message:9'] });
    expect(window.location.search).not.toContain('selection');
  });

  it('requires a server candidate snapshot for semantic all-matching selection', () => {
    const selection = new ExploreSelectionState();

    expect(() =>
      selection.selectAllMatching({
        mode: 'all_matching',
        predicate: { query: 'roadmap', search_mode: 'semantic' },
        exclusions: [],
        cacheRevision: 'cache-12',
        searchProvenance: { vector_generation: 8 },
        predicateFingerprint: predicateFingerprint({ query: 'roadmap', search_mode: 'semantic' }),
        resultGeneration: 3
      })
    ).toThrow('candidate snapshot');
  });

});

it('keeps archive state and restoration epoch when popping between Past runs', async () => {
  window.history.replaceState(null, '', '/');
  const state = new ExploreState(window);
  try {
    state.commitNavigation({ query: 'budget', activeRow: 'message:1', scrollAnchor: { key: 'message:1', offset: 12 } });
    state.openOperationHistory({});
    const firstRun = `op2.${'a'.repeat(32)}.firstRun`;
    state.openOperationHistory({ operationRunID: firstRun });
    state.openOperationHistory({ operationRunID: `op2.${'b'.repeat(32)}.secondRun` });
    const current = state.current;
    const archiveFields = Object.fromEntries(Object.entries(current).filter(([key]) => !key.startsWith('operation')));
    const epoch = state.restorationEpoch;
    const popped = new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }));
    window.history.back();
    await popped;
    expect(state.current.operationRunID).toBe(firstRun);
    expect(state.restorationEpoch).toBe(epoch);
    expect(state.current).toBe(current);
    expect(Object.fromEntries(Object.entries(state.current).filter(([key]) => !key.startsWith('operation')))).toEqual(archiveFields);
  } finally {
    state.destroy();
  }
});

it.each(['close', 'back'] as const)('returns Past runs to its opening page through %s after changing filters and detail', async action => {
  window.history.replaceState(null, '', '/?workspace=files');
  const state = new ExploreState(window);
  state.commitWorkspace('everything');
  state.replaceSearchDraft('budget', 'full_text');
  const opening = window.location.href;
  const runID = `op2.${'a'.repeat(32)}.exampleRun`;
  state.openOperationHistory({ operationKind: 'source_sync', operationRunID: runID });
  expect(state.current).toMatchObject({ operationHistory: true, operationKind: 'source_sync', operationRunID: runID });
  state.openOperationHistory({ operationKind: 'carddav_sync' });
  expect(state.current.operationRunID).toBeNull();
  state.openOperationHistory({ operationRunID: runID });
  expect(state.current.operationRunID).toBe(runID);
  let step = new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }));
  window.history.back();
  await step;
  expect(state.current.operationHistory).toBe(true);
  expect(state.current.operationKind).toBe('carddav_sync');
  expect(state.current.operationRunID).toBeNull();
  step = new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }));
  window.history.forward();
  await step;
  expect(state.current.operationRunID).toBe(runID);

  const popped = new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }));
  if (action === 'close') state.closeOperationHistory();
  else window.history.back();
  await popped;
  if (action === 'back') {
    for (let entry = 0; entry < 2; entry++) {
      const step = new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }));
      window.history.back();
      await step;
    }
  }
  expect(window.location.href).toBe(opening);
  expect(state.current.operationHistory).toBe(false);
  const previous = new Promise(resolve => window.addEventListener('popstate', resolve, { once: true }));
  window.history.back();
  await previous;
  expect(state.current.workspace).toBe('files');
  expect(state.current.operationHistory).toBe(false);
  state.destroy();
});

it('keeps embedded person navigation detached from shell history', () => {
  window.history.replaceState({ marker: 'outer' }, '', '/?workspace=relationships');
  const address = window.location.href;
  const state = new ExploreState(null);
  state.commitNavigation({ filters: [{ dimension: 'participant', values: ['42'] }] });
  state.commitNavigation({ selectedRow: 'message:9' });
  state.commitSearch('notes', 'full_text');
  expect(state.current.query).toBe('notes');
  expect(state.current.filters).toEqual([{ dimension: 'participant', values: ['42'] }]);
  expect(window.location.href).toBe(address);
  expect(window.history.state).toEqual({ marker: 'outer' });
  state.destroy();
});

it('preserves a conversation scope alongside a source drill-down in the URL', () => {
  const filters = [
    { dimension: 'conversation_scope' as const, values: ['conversation:812', 'source:2'] },
    { dimension: 'source' as const, values: ['1'] },
  ];
  const url = serializeExploreURLState({ ...defaultExploreURLState, filters });
  expect(parseExploreURLState(url).filters).toEqual(filters);
});

it('round-trips provider Inbox Unread filters through the URL', () => {
  const filters = [
    { dimension: 'inbox_state' as const, values: ['inbox', 'unknown'] },
    { dimension: 'read_state' as const, values: ['unread'] },
  ];
  const url = serializeExploreURLState({ ...defaultExploreURLState, filters });
  expect(parseExploreURLState(url).filters).toEqual(filters);
});

it.each([0, 7, 3660])('round trips the due horizon %s', horizon => {
  const state = { ...defaultExploreURLState, workspace: 'relationships' as const, relationshipCadence: 'due' as const, relationshipDueWithinDays: horizon };
  expect(parseExploreURLState(serializeExploreURLState(state))).toMatchObject({ relationshipCadence: 'due', relationshipDueWithinDays: horizon });
});
it.each([
  { cadence: 'due', horizon: -1, expected: 'due' },
  { cadence: 'due', horizon: 3661, expected: 'due' },
  { cadence: 'due', horizon: 1.5, expected: 'due' },
  { cadence: 'due', horizon: '7', expected: 'due' },
  { cadence: 'overdue', horizon: 7, expected: 'overdue' },
  { cadence: 'no_list', horizon: 7, expected: 'no_list' },
  { cadence: 'unknown', horizon: 7, expected: 'unknown' },
  { cadence: 'invalid', horizon: 7, expected: '' },
  { cadence: ['due'], horizon: 7, expected: '' },
])('normalizes cadence $cadence and horizon $horizon', ({ cadence, horizon, expected }) => {
  expect(parseExploreURLState(`?workspace=relationships&explore=${encodeURIComponent(JSON.stringify({ relationshipCadence: cadence, relationshipDueWithinDays: horizon }))}`)).toMatchObject({ relationshipCadence: expected, relationshipDueWithinDays: null });
});

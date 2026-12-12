import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import {
  SEARCH_MODE_PREFERENCE_KEY,
  VisibleLexicalCountCache,
  parseSearchMode,
} from './modes';
import { parseSearchCoverage } from './modes';

describe('search mode preference', () => {
  beforeEach(() => {
    localStorage.clear();
    vi.resetModules();
  });
  afterEach(() => vi.restoreAllMocks());

  it('uses a default for an invalid saved mode', async () => {
    localStorage.setItem(SEARCH_MODE_PREFERENCE_KEY, 'invalid');
    const { resolveInitialSearchMode } = await import('./modes');
    expect(resolveInitialSearchMode(undefined, 'semantic')).toBe('semantic');
  });

  it('restores an existing mode and gives the URL priority', async () => {
    localStorage.setItem(SEARCH_MODE_PREFERENCE_KEY, 'semantic');
    const { resolveInitialSearchMode } = await import('./modes');
    expect(resolveInitialSearchMode(undefined)).toBe('semantic');
    expect(resolveInitialSearchMode('hybrid')).toBe('hybrid');
  });

  it('uses a search mode saved in another tab when resolving another view', async () => {
    localStorage.setItem(SEARCH_MODE_PREFERENCE_KEY, 'full_text');
    const { resolveInitialSearchMode } = await import('./modes');
    expect(resolveInitialSearchMode(undefined)).toBe('full_text');
    localStorage.setItem(SEARCH_MODE_PREFERENCE_KEY, 'semantic');
    window.dispatchEvent(Object.assign(new Event('storage'), {
      key: SEARCH_MODE_PREFERENCE_KEY, newValue: 'semantic', storageArea: localStorage
    }));
    expect(resolveInitialSearchMode(undefined)).toBe('semantic');
  });

  it('keeps a selected mode when storage rejects writes', async () => {
    localStorage.setItem(SEARCH_MODE_PREFERENCE_KEY, 'semantic');
    const { rememberSearchMode, resolveInitialSearchMode } = await import('./modes');
    vi.spyOn(localStorage, 'setItem').mockImplementation(() => { throw new DOMException('full', 'QuotaExceededError'); });
    rememberSearchMode('hybrid');
    expect(resolveInitialSearchMode(undefined)).toBe('hybrid');
    expect(localStorage.getItem(SEARCH_MODE_PREFERENCE_KEY)).toBe('semantic');
  });

  it('validates the generated search coverage contract at runtime', () => {
    expect(parseSearchCoverage({
      status: 'ready', eligible_count: 2, embedded_count: 2, percentage: 100,
      cache_revision: 'cache-1', actions: ['retry']
    })).toMatchObject({ status: 'ready', actions: ['retry'] });
    expect(parseSearchCoverage({
      status: 'future_status', eligible_count: 2, embedded_count: 2, percentage: 100,
      cache_revision: 'cache-1', actions: []
    })).toBeUndefined();
    expect(parseSearchCoverage({
      status: 'ready', eligible_count: 2, embedded_count: 2, percentage: 100,
      cache_revision: 'cache-1', actions: ['future_action']
    })).toBeUndefined();
    expect(parseSearchCoverage({
      status: 'ready', eligible_count: 1.5, embedded_count: 2, percentage: 100,
      cache_revision: 'cache-1', actions: []
    })).toBeUndefined();
    expect(parseSearchCoverage({
      status: 'ready', eligible_count: 2, embedded_count: 2, percentage: 100,
      cache_revision: 'cache-1', actions: [], vector_generation: 1.25
    })).toBeUndefined();
    expect(parseSearchCoverage({
      status: 'ready', eligible_count: 2, embedded_count: 2, percentage: 100,
      cache_revision: 'cache-1', actions: [], vector_fingerprint: null
    })).toBeUndefined();
    expect(parseSearchCoverage({
      status: 'ready', eligible_count: 2, embedded_count: 2, percentage: 100,
      cache_revision: 'cache-1', actions: [], detail: 42
    })).toBeUndefined();
    expect(parseSearchCoverage({
      status: 'ready', eligible_count: 2, embedded_count: 2, percentage: 100,
      cache_revision: 'cache-1', actions: [], future_server_field: true
    })).toMatchObject({ future_server_field: true });
  });

});

describe('VisibleLexicalCountCache', () => {
  it('keys counts by canonical query, archive revision, authority, and row keys', () => {
    const cache = new VisibleLexicalCountCache(4);
    const first = cache.key({
      query: '  alpha   beta ', cacheRevision: 'cache-1', lexicalRevision: 'fts-1', rowKeys: ['b', 'a']
    });
    const equivalent = cache.key({
      query: 'alpha beta', cacheRevision: 'cache-1', lexicalRevision: 'fts-1', rowKeys: ['a', 'b']
    });

    expect(first).toBe(equivalent);
    cache.set(first, { a: 1, b: 2 });
    expect(cache.get(equivalent)).toEqual({ a: 1, b: 2 });
    expect(cache.key({ query: 'alpha beta', cacheRevision: 'cache-2', lexicalRevision: 'fts-1', rowKeys: ['a', 'b'] })).not.toBe(first);
    expect(cache.key({ query: 'alpha beta', cacheRevision: 'cache-1', lexicalRevision: 'fts-2', rowKeys: ['a', 'b'] })).not.toBe(first);
    const firstPredicate = cache.key({
      query: 'alpha beta', cacheRevision: 'cache-1', lexicalRevision: 'fts-1', rowKeys: ['a', 'b'],
      predicateFingerprint: 'domain=example.com'
    } as Parameters<typeof cache.key>[0]);
    const secondPredicate = cache.key({
      query: 'alpha beta', cacheRevision: 'cache-1', lexicalRevision: 'fts-1', rowKeys: ['a', 'b'],
      predicateFingerprint: 'domain=example.org'
    } as Parameters<typeof cache.key>[0]);
    expect(firstPredicate).not.toBe(secondPredicate);
  });

  it('invalidates old revisions and remains bounded', () => {
    const cache = new VisibleLexicalCountCache(2);
    cache.set('one', { a: 1 }, 'cache-1');
    cache.set('two', { b: 2 }, 'cache-1');
    cache.set('three', { c: 3 }, 'cache-1');

    expect(cache.size).toBe(2);
    expect(cache.get('one')).toBeUndefined();
    cache.invalidateRevision('cache-2');
    expect(cache.size).toBe(0);
  });
});

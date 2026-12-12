import { afterEach, describe, expect, it, vi } from 'vitest';

import {
  createAppearancePreferences,
  mergeSavedAppearance,
  rebaseVirtualScroll,
  tableViewportHeight
} from './preferences.svelte';

describe('appearance preferences', () => {
  afterEach(() => {
    document.documentElement.className = '';
    document.documentElement.removeAttribute('data-density');
    vi.unstubAllGlobals();
    sessionStorage.clear();
    localStorage.clear();
  });

  it('applies daemon settings as authoritative defaults', () => {
    const preferences = createAppearancePreferences({ theme: 'dark', density: 'comfortable' });

    expect(preferences.current).toEqual({ theme: 'dark', density: 'comfortable', overridden: false });
    expect(document.documentElement.dataset.density).toBe('comfortable');
    expect(document.documentElement.classList.contains('dark')).toBe(true);
  });

  it('merges only valid saved appearance values', () => {
    const current = { theme: 'system', density: 'compact' } as const;
    expect(mergeSavedAppearance(current, { theme: 'dark' })).toEqual({ theme: 'dark', density: 'compact' });
    expect(mergeSavedAppearance(current, { density: 'comfortable', defaultSearchMode: 'hybrid' }))
      .toEqual({ theme: 'system', density: 'comfortable' });
    expect(mergeSavedAppearance(current, { theme: 'neon', density: 'roomy' })).toEqual(current);
  });

  it('keeps temporary overrides session-scoped and leaves daemon defaults unchanged', () => {
    const preferences = createAppearancePreferences({ theme: 'light', density: 'compact' });
    preferences.setTemporary({ theme: 'dark', density: 'comfortable' });

    expect(preferences.defaults).toEqual({ theme: 'light', density: 'compact' });
    expect(preferences.current).toEqual({ theme: 'dark', density: 'comfortable', overridden: true });
    expect(sessionStorage.getItem('msgvault.appearance.override')).toBe(JSON.stringify({
      theme: 'dark', density: 'comfortable'
    }));
    expect(localStorage.getItem('msgvault.appearance.override')).toBeNull();

    const restored = createAppearancePreferences({ theme: 'system', density: 'compact' });
    expect(restored.current).toEqual({ theme: 'dark', density: 'comfortable', overridden: true });
    restored.clearTemporary();
    expect(restored.current).toEqual({ theme: 'system', density: 'compact', overridden: false });
  });

  it('keeps this tab’s appearance when another tab changes its theme', () => {
    const preferences = createAppearancePreferences({ theme: 'light', density: 'compact' });
    try {
      preferences.setTemporary({ theme: 'dark' });
      expect(document.documentElement.classList.contains('dark')).toBe(true);

      localStorage.setItem('msgvault.appearance.theme', 'light');
      window.dispatchEvent(Object.assign(new Event('storage'), {
        key: 'msgvault.appearance.theme', newValue: 'light', storageArea: localStorage
      }));

      expect(preferences.current.theme).toBe('dark');
      expect(document.documentElement.classList.contains('dark')).toBe(true);
    } finally {
      preferences.destroy();
    }
  });

  it('tracks system dark mode while system is effective and stops after disposal', () => {
    let listener: ((event: MediaQueryListEvent) => void) | undefined;
    const media = {
      matches: true,
      addEventListener: vi.fn((_name: string, handler: (event: MediaQueryListEvent) => void) => { listener = handler; }),
      removeEventListener: vi.fn()
    } as unknown as MediaQueryList;
    vi.stubGlobal('matchMedia', vi.fn(() => media));
    const preferences = createAppearancePreferences({ theme: 'system', density: 'compact' });
    expect(document.documentElement.classList.contains('dark')).toBe(true);

    Object.defineProperty(media, 'matches', { value: false });
    listener?.({ matches: false } as MediaQueryListEvent);
    expect(document.documentElement.classList.contains('dark')).toBe(false);

    preferences.destroy();
    expect(media.removeEventListener).toHaveBeenCalledWith('change', expect.any(Function));
  });

  it('keeps the other session override when one field is cleared', () => {
    sessionStorage.setItem('msgvault.appearance.override', JSON.stringify({ theme: 'dark', density: 'comfortable' }));
    const preferences = createAppearancePreferences({ theme: 'light', density: 'compact' });

    preferences.clearTemporary('theme');

    expect(sessionStorage.getItem('msgvault.appearance.override')).toBe(JSON.stringify({ density: 'comfortable' }));
    expect(createAppearancePreferences({ theme: 'light', density: 'compact' }).current)
      .toEqual({ theme: 'light', density: 'comfortable', overridden: true });
  });

  it('keeps the replacement subscription alive when a superseded instance disposes', () => {
    const unsubscribed = vi.fn();
    let currentListener: ((value: unknown) => void) | undefined;
    vi.stubGlobal('__KIT_UI_HOST_THEME_CHOICE__', {
      subscribe(run: (value: unknown) => void) {
        currentListener = run;
        run('quiet');
        return unsubscribed;
      }
    });

    const boot = createAppearancePreferences({ theme: 'system', density: 'compact' });
    const shell = createAppearancePreferences({ theme: 'system', density: 'compact' });
    expect(unsubscribed).toHaveBeenCalledTimes(1);

    // Boot cleanup runs after AppShell mounts and must not release AppShell's host subscription.
    boot.destroy();
    expect(unsubscribed).toHaveBeenCalledTimes(1);
    expect(currentListener).toBeTypeOf('function');

    shell.destroy();
    expect(unsubscribed).toHaveBeenCalledTimes(2);
  });

  it.each([
    [{ theme: 'sepia', density: 'compact' }, { density: 'compact' }],
    [{ theme: 'dark', density: 'spacious' }, { theme: 'dark' }],
    [{ theme: 'sepia', density: 'spacious' }, {}]
  ])('removes invalid parsed session values %#', (stored, retained) => {
    sessionStorage.setItem('msgvault.appearance.override', JSON.stringify(stored));

    const preferences = createAppearancePreferences({ theme: 'system', density: 'comfortable' });

    expect(preferences.temporary).toEqual(retained);
    if (Object.keys(retained).length === 0) {
      expect(sessionStorage.getItem('msgvault.appearance.override')).toBeNull();
    } else {
      expect(sessionStorage.getItem('msgvault.appearance.override')).toBe(JSON.stringify(retained));
    }
  });

  it('initializes and operates when every sessionStorage access throws', () => {
    const denied = (): never => { throw new DOMException('The operation is insecure.', 'SecurityError'); };
    vi.stubGlobal('sessionStorage', {
      getItem: denied, setItem: denied, removeItem: denied, clear: denied, key: denied, length: 0
    });

    const preferences = createAppearancePreferences({ theme: 'dark', density: 'comfortable' });
    expect(preferences.current).toEqual({ theme: 'dark', density: 'comfortable', overridden: false });

    preferences.setTemporary({ theme: 'light', density: 'compact' });
    expect(preferences.current).toEqual({ theme: 'light', density: 'compact', overridden: true });
    expect(document.documentElement.classList.contains('dark')).toBe(false);

    preferences.clearTemporary('theme');
    expect(preferences.current).toEqual({ theme: 'dark', density: 'compact', overridden: true });
    preferences.clearTemporary();
    expect(preferences.current).toEqual({ theme: 'dark', density: 'comfortable', overridden: false });
  });

  it('discards a corrupt override even when removeItem throws', () => {
    const removals: string[] = [];
    vi.stubGlobal('sessionStorage', {
      getItem: () => 'not-json{',
      setItem: (): never => { throw new DOMException('QuotaExceededError'); },
      removeItem: (key: string): never => {
        removals.push(key);
        throw new DOMException('The operation is insecure.', 'SecurityError');
      },
      clear: () => undefined,
      key: () => null,
      length: 1
    });

    const preferences = createAppearancePreferences({ theme: 'system', density: 'compact' });
    expect(preferences.temporary).toEqual({});
    expect(preferences.current).toEqual({ theme: 'system', density: 'compact', overridden: false });
    expect(removals).toEqual(['msgvault.appearance.override']);
  });

  it('derives row geometry from the computed CSS token', async () => {
    document.documentElement.style.removeProperty('--table-row-height');
    const style = document.createElement('style');
    style.textContent = `
      :root[data-density="compact"] { --table-row-height: 36px; }
      :root[data-density="comfortable"] { --table-row-height: 46px; }
    `;
    document.head.append(style);
    document.documentElement.dataset.density = 'compact';
    const { RowGeometry } = await import('./preferences.svelte');
    const geometry = new RowGeometry();
    expect(geometry.height).toBe(36);

    document.documentElement.dataset.density = 'comfortable';
    await new Promise((resolve) => setTimeout(resolve));
    expect(geometry.height).toBe(46);
    geometry.destroy();
    style.remove();
  });

  it('updates geometry at the compact breakpoint and removes its listener on disposal', async () => {
    const media = new EventTarget();
    vi.stubGlobal('matchMedia', vi.fn(() => media));
    document.documentElement.style.setProperty('--table-row-height', '36px');
    const { RowGeometry } = await import('./preferences.svelte');
    const geometry = new RowGeometry();
    expect(geometry.height).toBe(36);

    document.documentElement.style.setProperty('--table-row-height', '72px');
    media.dispatchEvent(new Event('change'));
    expect(geometry.height).toBe(72);
    geometry.destroy();
    document.documentElement.style.setProperty('--table-row-height', '36px');
    media.dispatchEvent(new Event('change'));
    expect(geometry.height).toBe(72);
  });

  it('has no geometry before CSS exists and becomes ready from a later computed token', async () => {
    document.documentElement.style.removeProperty('--table-row-height');
    document.documentElement.removeAttribute('data-density');
    const frames = new Map<number, FrameRequestCallback>();
    let nextFrame = 1;
    vi.stubGlobal('requestAnimationFrame', vi.fn((callback: FrameRequestCallback) => {
      const frame = nextFrame++;
      frames.set(frame, callback);
      return frame;
    }));
    vi.stubGlobal('cancelAnimationFrame', vi.fn((frame: number) => frames.delete(frame)));
    const { RowGeometry } = await import('./preferences.svelte');
    const geometry = new RowGeometry();
    expect(geometry.height).toBeUndefined();
    expect(frames.size).toBe(1);

    const style = document.createElement('style');
    style.textContent = ':root { --table-row-height: 37px; }';
    document.head.append(style);
    const [frame, callback] = [...frames.entries()][0]!;
    frames.delete(frame);
    callback(performance.now());

    expect(geometry.height).toBe(37);
    expect(frames.size).toBe(0);
    geometry.destroy();
    style.remove();
  });

  it('stops probing when CSS readiness remains unavailable', async () => {
    document.documentElement.style.removeProperty('--table-row-height');
    document.documentElement.removeAttribute('data-density');
    const frames = new Map<number, FrameRequestCallback>();
    let nextFrame = 1;
    vi.stubGlobal('requestAnimationFrame', vi.fn((callback: FrameRequestCallback) => {
      const frame = nextFrame++;
      frames.set(frame, callback);
      return frame;
    }));
    vi.stubGlobal('cancelAnimationFrame', vi.fn((frame: number) => frames.delete(frame)));
    const { RowGeometry } = await import('./preferences.svelte');
    const geometry = new RowGeometry();

    for (let attempt = 0; attempt < 300; attempt += 1) {
      expect(frames.size).toBe(1);
      const [frame, callback] = [...frames.entries()][0]!;
      frames.delete(frame);
      callback(performance.now());
    }

    expect(geometry.height).toBeUndefined();
    expect(frames.size).toBe(0);
    geometry.destroy();
  });

  it('cancels an unfinished CSS readiness probe on disposal', async () => {
    document.documentElement.style.removeProperty('--table-row-height');
    document.documentElement.removeAttribute('data-density');
    vi.stubGlobal('requestAnimationFrame', vi.fn(() => 42));
    const cancelAnimationFrame = vi.fn();
    vi.stubGlobal('cancelAnimationFrame', cancelAnimationFrame);
    const { RowGeometry } = await import('./preferences.svelte');
    const geometry = new RowGeometry();

    geometry.destroy();

    expect(cancelAnimationFrame).toHaveBeenCalledWith(42);
  });

  it('moves visible focus to the top and otherwise rebases the top row', () => {
    expect(rebaseVirtualScroll(3600, 36, 72, 110, 500)).toBe(7920);
    expect(rebaseVirtualScroll(3650, 72, 36, 0, 500)).toBe(1835);
    expect(rebaseVirtualScroll(249 * 36 + 5, 36, 46)).toBe(249 * 46 + 5);
  });

  it('excludes the sticky table header from the virtualized row viewport', () => {
    expect(tableViewportHeight(360, 30, 800)).toBe(330);
    expect(tableViewportHeight(900, 34, 640)).toBe(606);
    expect(tableViewportHeight(20, 30, 800)).toBe(0);
  });
});

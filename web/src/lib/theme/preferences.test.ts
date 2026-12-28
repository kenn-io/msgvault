import { afterEach, describe, expect, it, vi } from 'vitest';

import { rebaseVirtualScroll, tableViewportHeight } from './preferences.svelte';

function otherTabSets(key: string, value: string): void {
  localStorage.setItem(key, value);
  window.dispatchEvent(Object.assign(new Event('storage'), { key, newValue: value, storageArea: localStorage }));
}

describe('appearance preferences', () => {
  let stop: (() => void) | undefined;

  /** Loads the module afresh, as a page load does, and starts it. */
  async function visit() {
    stop?.();
    vi.resetModules();
    const { appearance, startAppearance } = await import('./preferences.svelte');
    stop = startAppearance();
    return appearance;
  }

  afterEach(() => {
    stop?.();
    stop = undefined;
    document.documentElement.className = '';
    document.documentElement.removeAttribute('data-density');
    vi.unstubAllGlobals();
    localStorage.clear();
  });

  it('starts from the system theme and compact density', async () => {
    const appearance = await visit();

    expect([appearance.theme, appearance.density]).toEqual(['system', 'compact']);
    expect(document.documentElement.dataset.density).toBe('compact');
  });

  it('keeps a pick in the browser for the next visit', async () => {
    const first = await visit();
    first.setTheme('dark');
    first.setDensity('comfortable');
    stop?.();
    document.documentElement.className = '';
    document.documentElement.removeAttribute('data-density');

    const appearance = await visit();

    expect([appearance.theme, appearance.density]).toEqual(['dark', 'comfortable']);
    expect(document.documentElement.classList.contains('dark')).toBe(true);
    expect(document.documentElement.dataset.density).toBe('comfortable');
  });

  it('follows a pick made in another tab', async () => {
    const appearance = await visit();

    otherTabSets('msgvault.appearance.theme', 'dark');
    otherTabSets('msgvault.appearance.density', 'comfortable');

    expect([appearance.theme, appearance.density]).toEqual(['dark', 'comfortable']);
    expect(document.documentElement.classList.contains('dark')).toBe(true);
    expect(document.documentElement.dataset.density).toBe('comfortable');
  });

  it('ignores stored values it does not offer', async () => {
    localStorage.setItem('msgvault.appearance.theme', 'sepia');
    localStorage.setItem('msgvault.appearance.density', 'spacious');

    const appearance = await visit();

    expect([appearance.theme, appearance.density]).toEqual(['system', 'compact']);
  });

  it('still applies picks when the browser blocks storage', async () => {
    const denied = (): never => { throw new DOMException('The operation is insecure.', 'SecurityError'); };
    vi.stubGlobal('localStorage', {
      getItem: denied, setItem: denied, removeItem: denied, clear: () => undefined, key: denied, length: 0
    });
    const appearance = await visit();

    appearance.setTheme('dark');
    appearance.setDensity('comfortable');

    expect([appearance.theme, appearance.density]).toEqual(['dark', 'comfortable']);
    expect(document.documentElement.dataset.density).toBe('comfortable');
  });

  it('tracks system dark mode while system is selected and stops after disposal', async () => {
    let listener: ((event: MediaQueryListEvent) => void) | undefined;
    const media = {
      matches: true,
      addEventListener: vi.fn((_name: string, handler: (event: MediaQueryListEvent) => void) => { listener = handler; }),
      removeEventListener: vi.fn()
    } as unknown as MediaQueryList;
    vi.stubGlobal('matchMedia', vi.fn(() => media));
    await visit();
    expect(document.documentElement.classList.contains('dark')).toBe(true);

    Object.defineProperty(media, 'matches', { value: false });
    listener?.({ matches: false } as MediaQueryListEvent);
    expect(document.documentElement.classList.contains('dark')).toBe(false);

    stop?.();
    expect(media.removeEventListener).toHaveBeenCalledWith('change', expect.any(Function));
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

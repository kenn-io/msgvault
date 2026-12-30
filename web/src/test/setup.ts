import { cleanup, configure } from '@testing-library/svelte';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { afterAll, afterEach, beforeEach, vi } from 'vitest';

// The one-second default is too short for large lists on a busy machine.
configure({ asyncUtilTimeout: 3_000 });

const densityCSS = readFileSync(join(process.cwd(), 'src/styles/density.css'), 'utf8');

const compactRowHeight = /--row-height:\s*([^;]+);/.exec(densityCSS)?.[1]?.trim();
if (!compactRowHeight) throw new Error('density.css must define --row-height');

// Browser Storage exposes each key as an enumerable own property. kit-ui's
// telemetry reads claims back with Object.keys, so a Map that only implements
// getItem never reports a claim and the reporter posts again until the heap dies.
function createMemoryStorage(): Storage {
  const data = new Map<string, string>();
  const storage = Object.create(null) as Storage;
  const forget = (key: string) => {
    data.delete(key);
    delete storage[key as keyof Storage];
  };
  Object.defineProperties(storage, {
    length: {
      enumerable: false,
      get() {
        return data.size;
      }
    },
    clear: {
      configurable: true,
      enumerable: false,
      writable: true,
      value() {
        for (const key of [...data.keys()]) forget(key);
      }
    },
    getItem: {
      configurable: true,
      enumerable: false,
      writable: true,
      value(key: string) {
        return data.get(key) ?? null;
      }
    },
    key: {
      configurable: true,
      enumerable: false,
      writable: true,
      value(index: number) {
        return Array.from(data.keys())[index] ?? null;
      }
    },
    removeItem: {
      configurable: true,
      enumerable: false,
      writable: true,
      value(key: string) {
        forget(key);
      }
    },
    setItem: {
      configurable: true,
      enumerable: false,
      writable: true,
      value(key: string, value: string) {
        data.set(key, value);
        if (Object.prototype.hasOwnProperty.call(storage, key)) return;
        Object.defineProperty(storage, key, {
          configurable: true,
          enumerable: true,
          get() {
            return data.get(key) ?? null;
          },
          set(next: string) {
            data.set(key, next);
          }
        });
      }
    }
  });
  return storage;
}

// Node may expose a warning-producing localStorage getter when no backing file
// is configured. Unit tests need deterministic, isolated browser storage.
Object.defineProperty(globalThis, 'localStorage', {
  configurable: true,
  writable: true,
  value: createMemoryStorage()
});

Object.defineProperty(globalThis, 'sessionStorage', {
  configurable: true,
  writable: true,
  value: createMemoryStorage()
});

class TestResizeObserver implements ResizeObserver {
  readonly root = null;
  readonly rootMargin = '0px';
  readonly thresholds = [];
  disconnect(): void {}
  observe(): void {}
  unobserve(): void {}
  takeRecords(): ResizeObserverEntry[] {
    return [];
  }
}

Object.defineProperty(globalThis, 'ResizeObserver', {
  configurable: true,
  writable: true,
  value: TestResizeObserver
});

// jsdom has no layout or intersection notifications. kit-ui uses this to
// load more Typeahead rows near the end of a long list; scrolling is tested
// in the browser suite.
class TestIntersectionObserver implements IntersectionObserver {
  readonly root = null;
  readonly rootMargin = '0px';
  readonly thresholds = [0];
  disconnect(): void {}
  observe(): void {}
  unobserve(): void {}
  takeRecords(): IntersectionObserverEntry[] {
    return [];
  }
}

Object.defineProperty(globalThis, 'IntersectionObserver', {
  configurable: true,
  writable: true,
  value: TestIntersectionObserver
});

Object.defineProperty(Element.prototype, 'scrollIntoView', {
  configurable: true,
  writable: true,
  value() {}
});

// jsdom has no FontFaceSet. kit-ui listens for font-loading events to resize
// tables and action grids; use a real event target so cleanup works too.
Object.defineProperty(document, 'fonts', {
  configurable: true,
  value: new EventTarget()
});

// kit-ui's AppSidebar imports Svelte's window.devicePixelRatio binding, which
// calls matchMedia while the module loads. jsdom does not provide it.
if (typeof window.matchMedia !== 'function') {
  Object.defineProperty(window, 'matchMedia', {
    configurable: true,
    writable: true,
    value(query: string): MediaQueryList {
      return {
        matches: false,
        media: query,
        onchange: null,
        addListener() {},
        removeListener() {},
        addEventListener() {},
        removeEventListener() {},
        dispatchEvent() {
          return false;
        }
      };
    }
  });
}

beforeEach(() => {
  document.documentElement.dataset.density = 'compact';
  document.documentElement.style.setProperty('--table-row-height', compactRowHeight);
  document.documentElement.style.setProperty('--table-short-row-height', compactRowHeight);
});

afterEach(() => {
  cleanup();
  document.documentElement.style.removeProperty('--table-row-height');
  document.documentElement.style.removeProperty('--table-short-row-height');
  localStorage.clear();
  sessionStorage.clear();
  // Saved settings that live as long as their module reload on this event.
  // Test files share modules, so a kept value would reach the next file.
  window.dispatchEvent(Object.assign(new Event('storage'), { key: null, storageArea: localStorage }));
});

// Files in a worker share these objects. Record them before each file and undo
// whatever the file replaced, including plain assignments that Vitest cannot
// restore.
const sharedObjects: object[] = [
  URL,
  navigator,
  document,
  Date.prototype,
  Element.prototype,
  HTMLElement.prototype,
  HTMLAnchorElement.prototype,
];
const original = sharedObjects.map((object) => Object.getOwnPropertyDescriptors(object) as PropertyDescriptorMap);
const { innerWidth, innerHeight } = window;

afterAll(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.unstubAllEnvs();
  sharedObjects.forEach((object, index) => {
    const before = original[index]!;
    for (const key of Object.keys(Object.getOwnPropertyDescriptors(object))) {
      const now = Object.getOwnPropertyDescriptor(object, key);
      if (!now?.configurable) continue;
      const was = before[key];
      if (!was) Reflect.deleteProperty(object, key);
      else if (was.value !== now.value || was.get !== now.get || was.set !== now.set) Object.defineProperty(object, key, was);
    }
  });
  // Svelte adds a component's styles again when it next mounts. Left in place,
  // they slow every role query, which matches each element against each rule.
  document.head.replaceChildren();
  document.body.replaceChildren();
  window.innerWidth = innerWidth;
  window.innerHeight = innerHeight;
});

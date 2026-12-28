import {
  MEDIA,
  Setting,
  cleanupTheme,
  getThemeMode,
  initTheme,
  setThemeMode,
  type ThemeMode
} from '@kenn-io/kit-ui';

export type ThemePreference = ThemeMode;
export type DensityPreference = 'compact' | 'comfortable';

const THEME_STORAGE_KEY = 'msgvault.appearance.theme';
const DENSITY_STORAGE_KEY = 'msgvault.appearance.density';
const ROW_GEOMETRY_READINESS_FRAMES = 300;

export class RowGeometry {
  height = $state<number | undefined>();
  #media: MediaQueryList | undefined;
  #breakpointChanged = () => this.#read();
  #observer: MutationObserver | undefined;
  #readinessFrame: number | undefined;
  #readinessAttempts = 0;

  constructor(private token = '--table-row-height') {
    this.#read();
    if (typeof matchMedia === 'function') {
      this.#media = matchMedia(MEDIA.compact);
      this.#media.addEventListener('change', this.#breakpointChanged);
    }
    if (typeof document !== 'undefined' && typeof MutationObserver !== 'undefined') {
      this.#observer = new MutationObserver(() => this.#read());
      this.#observer.observe(document.documentElement, { attributes: true, attributeFilter: ['data-density'] });
    }
    this.#probeReadiness();
  }

  destroy(): void {
    this.#media?.removeEventListener('change', this.#breakpointChanged);
    this.#observer?.disconnect();
    this.#stopReadinessProbe();
  }

  #read(): void {
    if (typeof document === 'undefined') return;
    const parsed = Number.parseFloat(getComputedStyle(document.documentElement).getPropertyValue(this.token));
    if (Number.isFinite(parsed) && parsed > 0) {
      this.height = parsed;
      this.#stopReadinessProbe();
    }
  }

  #probeReadiness(): void {
    if (
      this.height !== undefined || this.#readinessFrame !== undefined ||
      this.#readinessAttempts >= ROW_GEOMETRY_READINESS_FRAMES ||
      typeof requestAnimationFrame !== 'function'
    ) return;
    this.#readinessFrame = requestAnimationFrame(() => {
      this.#readinessFrame = undefined;
      this.#readinessAttempts += 1;
      this.#read();
      this.#probeReadiness();
    });
  }

  #stopReadinessProbe(): void {
    if (this.#readinessFrame === undefined) return;
    if (typeof cancelAnimationFrame === 'function') cancelAnimationFrame(this.#readinessFrame);
    this.#readinessFrame = undefined;
  }
}

let savedDensity = $state.raw(densitySetting());

/** This browser's theme and density, which every control reads and sets. */
export const appearance = {
  get theme(): ThemePreference {
    return getThemeMode();
  },
  get density(): DensityPreference {
    return savedDensity.value;
  },
  setTheme(theme: ThemePreference): void {
    setThemeMode(theme);
  },
  setDensity(density: DensityPreference): void {
    savedDensity.set(density);
    applyDensity();
  }
};

/** Applies the saved appearance and follows other tabs' changes until the returned function runs. */
export function startAppearance(): () => void {
  initTheme({ storageKey: THEME_STORAGE_KEY });
  savedDensity = densitySetting();
  applyDensity();
  return cleanupTheme;
}

function densitySetting(): Setting<DensityPreference> {
  return new Setting<DensityPreference>(DENSITY_STORAGE_KEY, 'compact', {
    parse: (text) => (text === 'compact' || text === 'comfortable' ? text : undefined)
  }, { onExternalChange: applyDensity });
}

function applyDensity(): void {
  document.documentElement.dataset.density = savedDensity.value;
}

export function scrollPositionAnchor(scrollTop: number, height: number, count: number): { index: number; offset: number } {
  const index = Math.min(count - 1, Math.max(0, Math.floor(scrollTop / height)));
  return { index, offset: scrollTop - index * height };
}

export function rebaseVirtualScroll(scrollTop: number, previousHeight: number, nextHeight: number, focusedIndex = -1, viewportHeight = 0): number {
  if (previousHeight <= 0 || nextHeight <= 0 || previousHeight === nextHeight) return scrollTop;
  const focusedOffset = focusedIndex * previousHeight - scrollTop;
  if (focusedIndex >= 0 && focusedOffset >= 0 && focusedOffset < viewportHeight) {
    return focusedIndex * nextHeight;
  }
  const anchorIndex = Math.floor(scrollTop / previousHeight);
  const offset = Math.min(scrollTop - anchorIndex * previousHeight, nextHeight - 1);
  return anchorIndex * nextHeight + offset;
}

export function tableViewportHeight(
  containerHeight: number,
  stickyHeaderHeight: number,
  windowHeight: number
): number {
  const container = containerHeight > 0 ? containerHeight : 360;
  const windowCap = windowHeight > 0 ? windowHeight : 360;
  return Math.max(0, Math.min(container, windowCap) - Math.max(0, stickyHeaderHeight));
}

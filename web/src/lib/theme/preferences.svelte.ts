import {
  MEDIA,
  Setting,
  cleanupTheme,
  initTheme,
  setThemeMode,
  type ThemeMode
} from '@kenn-io/kit-ui';
import { untrack } from 'svelte';

export type ThemePreference = 'system' | 'light' | 'dark';
export type DensityPreference = 'compact' | 'comfortable';

export interface AppearanceDefaults {
  theme: ThemePreference;
  density: DensityPreference;
}

export interface SavedAppearance {
  theme?: string;
  density?: string;
  defaultSearchMode?: string;
}

export interface AppearanceSnapshot extends AppearanceDefaults {
  overridden: boolean;
}

const STORAGE_KEY = 'msgvault.appearance.override';
const KIT_THEME_STORAGE_KEY = 'msgvault.appearance.theme';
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

let activeAppearance: AppearancePreferences | undefined;

export class AppearancePreferences {
  #defaults = $state<AppearanceDefaults>({ theme: 'system', density: 'compact' });
  #override = $state<Partial<AppearanceDefaults>>({});
  #savedOverride: Setting<Partial<AppearanceDefaults>>;

  constructor(defaults: AppearanceDefaults) {
    this.#defaults = validDefaults(defaults);
    this.#savedOverride = readOverride();
    this.#override = untrack(() => this.#savedOverride.value);
    activeAppearance = this;
    initTheme({ storageKey: KIT_THEME_STORAGE_KEY, storage: 'session' });
    this.#apply();
  }

  get defaults(): AppearanceDefaults {
    return { ...this.#defaults };
  }

  get current(): AppearanceSnapshot {
    return {
      theme: this.#override.theme ?? this.#defaults.theme,
      density: this.#override.density ?? this.#defaults.density,
      overridden: this.#override.theme !== undefined || this.#override.density !== undefined
    };
  }

  get temporary(): Readonly<Partial<AppearanceDefaults>> {
    return { ...this.#override };
  }

  setDefaults(defaults: AppearanceDefaults): void {
    this.#defaults = validDefaults(defaults);
    this.#apply();
  }

  setTemporary(override: Partial<AppearanceDefaults>): void {
    this.#override = {
      ...this.#override,
      ...(override.theme && isTheme(override.theme) ? { theme: override.theme } : {}),
      ...(override.density && isDensity(override.density) ? { density: override.density } : {})
    };
    this.#savedOverride.set(this.#override);
    this.#apply();
  }

  clearTemporary(kind?: keyof AppearanceDefaults): void {
    if (kind) {
      const next = { ...this.#override };
      delete next[kind];
      this.#override = next;
    } else this.#override = {};
    if (Object.keys(this.#override).length > 0) this.#savedOverride.set(this.#override);
    else this.#savedOverride.reset();
    this.#apply();
  }

  destroy(): void {
    // Only the instance that owns the active kit-ui theme subscription may
    // tear it down; a handoff from the boot screen to AppShell constructs the
    // replacement before the prior effect cleanup runs.
    if (activeAppearance === this) {
      activeAppearance = undefined;
      cleanupTheme();
    }
  }

  #apply(): void {
    if (typeof document === 'undefined') return;
    const current = this.current;
    setThemeMode(current.theme as ThemeMode);
    document.documentElement.dataset.density = current.density;
  }
}

export function createAppearancePreferences(defaults: AppearanceDefaults): AppearancePreferences {
  return new AppearancePreferences(defaults);
}

export function mergeSavedAppearance(current: AppearanceDefaults, saved: SavedAppearance): AppearanceDefaults {
  return {
    theme: saved.theme !== undefined && isTheme(saved.theme) ? saved.theme : current.theme,
    density: saved.density !== undefined && isDensity(saved.density) ? saved.density : current.density
  };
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

function validDefaults(defaults: AppearanceDefaults): AppearanceDefaults {
  return {
    theme: isTheme(defaults.theme) ? defaults.theme : 'system',
    density: isDensity(defaults.density) ? defaults.density : 'compact'
  };
}

function readOverride(): Setting<Partial<AppearanceDefaults>> {
  let found = false;
  const setting = new Setting<Partial<AppearanceDefaults>>(STORAGE_KEY, {}, {
    parse(text) {
      found = true;
      try {
        const parsed = JSON.parse(text) as Partial<AppearanceDefaults>;
        return {
          ...(parsed.theme && isTheme(parsed.theme) ? { theme: parsed.theme } : {}),
          ...(parsed.density && isDensity(parsed.density) ? { density: parsed.density } : {})
        };
      } catch {
        return undefined;
      }
    },
    format: (value) => JSON.stringify(value)
  }, { storage: 'session' });
  if (found) {
    const value = untrack(() => setting.value);
    if (Object.keys(value).length) setting.set(value);
    else setting.reset();
  }
  return setting;
}

function isTheme(value: string): value is ThemePreference {
  return value === 'system' || value === 'light' || value === 'dark';
}

function isDensity(value: string): value is DensityPreference {
  return value === 'compact' || value === 'comfortable';
}

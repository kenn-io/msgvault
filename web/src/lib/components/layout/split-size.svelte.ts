import { Setting } from '@kenn-io/kit-ui';

export const savedSplitSizes = new Map<string, Setting<number | undefined>>();

export function savedSplitSize(key: string): Setting<number | undefined> {
  let setting = savedSplitSizes.get(key);
  if (!setting) {
    setting = new Setting<number | undefined>(key, undefined, {
      parse(text) {
        if (!text.trim()) return undefined;
        const size = Number(text);
        return Number.isFinite(size) && size >= 0 ? size : undefined;
      }
    });
    savedSplitSizes.set(key, setting);
  }
  return setting;
}

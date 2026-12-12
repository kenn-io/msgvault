import { Drafts, draftKey } from '@kenn-io/kit-ui';

const drafts = new Drafts('msgvault');

export function textDraft(...parts: string[]) {
  const key = draftKey(...parts);
  return {
    read(fallback = ''): string {
      const saved = drafts.get(key);
      if (saved === undefined) return fallback;
      try {
        const value: unknown = JSON.parse(saved);
        return typeof value === 'string' ? value : fallback;
      } catch {
        return fallback;
      }
    },
    write(value: string): void { drafts.set(key, JSON.stringify(value)); },
    clear(): void { drafts.discard(key); },
  };
}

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
    write(value: string, preserveEmpty = false): void {
      drafts.set(key, value || preserveEmpty ? JSON.stringify(value) : '');
    },
    clearIfSubmitted(value: string, fallback = ''): boolean {
      if (this.read(fallback) !== value) return false;
      this.clear();
      return true;
    },
    clear(): void { drafts.discard(key); },
  };
}

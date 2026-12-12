import { Drafts, draftKey } from '@kenn-io/kit-ui';

const drafts = new Drafts('msgvault');
const revisions = new Map<string, number>();
const prefix = 'kit-ui:draft:msgvault:';
if (typeof window !== 'undefined') {
  window.addEventListener('storage', event => {
    if (!event.key?.startsWith(prefix)) return;
    const revisionKey = event.key.slice(prefix.length);
    revisions.set(revisionKey, (revisions.get(revisionKey) ?? 0) + 1);
  });
}

export function textDraft(...parts: string[]) {
  const key = draftKey(...parts);
  const revisionKey = encodeURIComponent(key);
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
      revisions.set(revisionKey, (revisions.get(revisionKey) ?? 0) + 1);
      drafts.set(key, value || preserveEmpty ? JSON.stringify(value) : '');
    },
    snapshot(fallback = '') { return { value: this.read(fallback), revision: revisions.get(revisionKey) ?? 0 }; },
    clearIfUnchanged(snapshot: { value: string; revision: number }, fallback = ''): boolean {
      if ((revisions.get(revisionKey) ?? 0) !== snapshot.revision || this.read(fallback) !== snapshot.value) return false;
      this.clear();
      return true;
    },
    clear(): void { revisions.set(revisionKey, (revisions.get(revisionKey) ?? 0) + 1); drafts.discard(key); },
  };
}

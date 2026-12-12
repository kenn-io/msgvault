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

/** The idempotency key of a submission whose outcome is unknown, saved beside its draft so a retry from a remounted view reuses it. */
export function retryDraft(...parts: string[]) {
  const key = draftKey('retry', ...parts);
  return {
    saved(): unknown[] {
      try {
        const value: unknown = JSON.parse(drafts.get(key) ?? '[]');
        return Array.isArray(value) ? value : [];
      } catch {
        return [];
      }
    },
    identity(fingerprint: string): string {
      const [id, saved] = this.saved();
      if (typeof id === 'string' && saved === fingerprint) return id;
      const fresh = globalThis.crypto.randomUUID();
      drafts.set(key, JSON.stringify([fresh, fingerprint]));
      return fresh;
    },
    /** Forgets the key, or only the given one once its submission is confirmed. */
    clear(id?: string): void { if (id === undefined || this.saved()[0] === id) drafts.discard(key); },
  };
}

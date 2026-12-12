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

export interface RetryIdentity { id: string; addedAt: string; fingerprint: string }
export function retryDraft(...parts: string[]) {
  const key = draftKey('retry', ...parts);
  return {
    read(): RetryIdentity | undefined {
      try {
        const value = JSON.parse(drafts.get(key) ?? 'null');
        return [value?.id, value?.addedAt, value?.fingerprint].every((field) => typeof field === 'string') ? value : undefined;
      } catch {
        return undefined;
      }
    },
    write(identity: RetryIdentity): void { drafts.set(key, JSON.stringify(identity)); },
    identity(fingerprint: string, makeID: () => string): RetryIdentity {
      const saved = this.read();
      if (saved?.fingerprint === fingerprint) return saved;
      const fresh = { id: makeID(), addedAt: new Date().toISOString(), fingerprint };
      this.write(fresh);
      return fresh;
    },
    clear(): void { drafts.discard(key); },
  };
}

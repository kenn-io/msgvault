import { Drafts, draftKey } from '@kenn-io/kit-ui';

const drafts = new Drafts('msgvault');
export function textDraft(...parts: string[]) {
  const key = draftKey(...parts);
  return {
    read(fallback = ''): string { return drafts.get(key) ?? fallback; },
    write(value: string): void { drafts.set(key, value); },
    clear(): void { drafts.discard(key); },
  };
}

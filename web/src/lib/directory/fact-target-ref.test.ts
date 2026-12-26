import { describe, expect, it } from 'vitest';

import { encodeFactTargetRef } from './fact-target-ref';

const revision = `sha256:${'a'.repeat(64)}`;

describe('fact target references', () => {
  it('keeps the colons of a key', () => {
    expect(encodeFactTargetRef({ kind: 'attribute', key: 'work:email:primary', revision }))
      .toBe(`attribute:work:email:primary:${revision}`);
  });

  it.each([
    [{ kind: 'relationship', key: 'email', revision }],
    [{ kind: 'attribute', key: '', revision }],
    [{ kind: 'attribute', key: ' email ', revision }],
    [{ kind: 'employment', key: 'role', revision: 'v1' }],
    [{ kind: 'employment', key: 'role', revision: `sha256:${'A'.repeat(64)}` }],
    [{ kind: 'employment', key: 'role', revision: ` sha256:${'a'.repeat(64)}` }]
  ])('rejects a malformed generated target %#', (target) => {
    expect(encodeFactTargetRef(target)).toBeUndefined();
  });
});

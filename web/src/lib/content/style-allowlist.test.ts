import { describe, expect, it } from 'vitest';
import { sanitizeInlineStyle } from './style-allowlist';

describe('sanitizeInlineStyle comments', () => {
  it.each([
    ['color: red; /* a; b */ font-weight: bold', 'color: red; font-weight: bold'],
    ['color:/**/red', 'color: red'],
    ['color: red; /* never closed; font-weight: bold', 'color: red; font-weight: bold'],
  ])('reads %s', (style, want) => { expect(sanitizeInlineStyle(style)).toBe(want); });
});

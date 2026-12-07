import { describe, expect, it } from 'vitest';
import type { PersonContactPoint, PersonIdentifier } from '../api/generated/models';
import { contactRoutes, mailtoHref } from './contact-links';

const point = (address_kind: string, original_value: string, normalization = 'none', normalized_value = original_value) => ({ address_kind, original_value, normalization, normalized_value }) as PersonContactPoint;
const identifier = (type: string, value: string) => ({ type, value }) as PersonIdentifier;
const dial = (value: string, normalized?: string, normalization = 'phone_e164') => (normalized === undefined ? contactRoutes(undefined, [identifier('phone', value)]) : contactRoutes([point('phone', value, normalization, normalized)])).call[0]?.href.slice(4) ?? null;

describe('contact links', () => {
  it.each([
    ['00123456789012345', '+123456789012345', '+123456789012345'],
    ['00123456789012345', '+123456789012345', '+123456789012345', 'by_address_kind'],
    ['020 7946 0018', '+02079460018', null],
    ['+02079460018', undefined, null],
    ['020 7946 0018', undefined, '02079460018'],
    ['tel:+44 (0)20 7946 0018', undefined, '+442079460018'],
    ['5550101 / 5550102', '+55501015550102', null],
    ['00123456789012345', undefined, '+123456789012345'],
    ['12', undefined, null],
  ])('chooses a dial target for %s', (value, normalized, expected, normalization?: string) => {
    expect(dial(value, normalized, normalization)).toBe(expected);
  });
  it('encodes email addresses and rejects malformed values', () => {
    expect(mailtoHref(' a+tag@example.com ')).toBe('mailto:a%2Btag@example.com');
    expect(mailtoHref('a?body=x@example.com')).toBe('mailto:a%3Fbody%3Dx@example.com');
    for (const value of ['a@@example.com', '@example.com', 'a@']) expect(mailtoHref(value)).toBeNull();
  });
  it.each(['tel:5550102;phone-context=+1202;ext=42', 'tel:5550102;ext=42;phone-context=+1202', 'tel:%2B12025550102;ext=42'])('preserves matching extensions and ignores a stale URI: %s', uri => {
    const routes = contactRoutes([
      { ...point('phone', '+15550102030', 'phone_e164', '+15550102030'), uri: 'tel:+15550102030;ext=42' },
      { ...point('phone', '+15550102030', 'phone_e164', '+15550102030'), uri: 'tel:+15550102030;ext=43' },
      { ...point('phone', '+15550102031', 'phone_e164', '+15550102031'), uri: 'tel:+15550102030;ext=44' },
      { ...point('phone', '+12025550102', 'phone_e164', '+12025550102'), uri },
    ]);
    expect(routes.call).toEqual([
      { label: '+15550102030 ext. 42', href: 'tel:+15550102030;ext=42' },
      { label: '+15550102030 ext. 43', href: 'tel:+15550102030;ext=43' },
      { label: '+15550102031', href: 'tel:+15550102031' },
      { label: '+12025550102 ext. 42', href: 'tel:+12025550102;ext=42' },
    ]);
    expect(routes.message).toEqual([
      { label: '+15550102030', href: 'sms:+15550102030' },
      { label: '+15550102031', href: 'sms:+15550102031' },
      { label: '+12025550102', href: 'sms:+12025550102' },
    ]);
  });
  it('preserves distinct extensions when a saved number is reformatted', () => {
    const routes = contactRoutes([
      { ...point('phone', '+1 (555) 010-2030', 'phone_e164', '+15550102030'), uri: 'tel:+15550102030;ext=42' },
      { ...point('phone', '+1 (555) 010-2030', 'phone_e164', '+15550102030'), uri: 'tel:+15550102030;ext=43' },
    ]);
    expect(routes.call.map(route => route.href)).toEqual(['tel:+15550102030;ext=42', 'tel:+15550102030;ext=43']);
  });
  it('keeps a saved extension out of the base number', () => {
    const routes = contactRoutes([point('phone', 'tel:2025550102;ext=42', 'phone_e164', '+202555010242')]);
    expect([routes.call[0]?.href, routes.message[0]?.href]).toEqual(['tel:2025550102;ext=42', 'sms:2025550102']);
  });
  it('preserves an international number with a saved extension', () => {
    const routes = contactRoutes([point('phone', 'tel:00123456789012345;ext=42', 'phone_e164', '+12345678901234542')]);
    expect([routes.call[0]?.href, routes.message[0]?.href]).toEqual(['tel:+123456789012345;ext=42', 'sms:+123456789012345']);
    const savedUri = contactRoutes([{ ...point('phone', '00123456789012345', 'phone_e164', '+123456789012345'), uri: 'tel:00123456789012345;ext=42' }]);
    expect([savedUri.call[0]?.href, savedUri.message[0]?.href]).toEqual(['tel:+123456789012345;ext=42', 'sms:+123456789012345']);
  });
  it('prefers saved points, deduplicates exact targets, and falls back to identifiers', () => {
    expect(contactRoutes([point('phone', '(555) 010-2030', 'phone_e164', '+15550102030'), point('phone', '5550102030', 'phone_e164', '+15550102030')], [identifier('email', 'a@example.com')])).toEqual({
      call: [{ label: '(555) 010-2030', href: 'tel:+15550102030' }], message: [{ label: '(555) 010-2030', href: 'sms:+15550102030' }], email: []
    });
    expect(contactRoutes([point('url', 'https://example.com')], [identifier('email', 'a@example.com')]).email).toEqual([{ label: 'a@example.com', href: 'mailto:a@example.com' }]);
    expect(contactRoutes()).toEqual({ call: [], message: [], email: [] });
  });
});

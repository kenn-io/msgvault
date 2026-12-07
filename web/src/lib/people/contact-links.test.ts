import { describe, expect, it } from 'vitest';
import type { PersonContactPoint, PersonIdentifier } from '../api/generated/models';
import { contactRoutes, mailtoHref } from './contact-links';

const point = (address_kind: string, original_value: string, normalization?: string, normalized_value?: string) => ({ address_kind, original_value, normalization, normalized_value }) as PersonContactPoint;
const identifier = (type: string, value: string, display_value?: string) => ({ type, value, display_value }) as PersonIdentifier;
const phone = (value: string, normalized?: string) => contactRoutes([point('phone', value, normalized === undefined ? undefined : 'phone_e164', normalized)]);
const dial = (value: string, normalized?: string) => phone(value, normalized).call[0]?.href.slice(4) ?? null;

describe('contact links', () => {
  it.each([
    ['0044 20 7946 0018', '+442079460018', '+442079460018'],
    ['00123456789012345', '+123456789012345', '+123456789012345'],
    ['020 7946 0018', '+02079460018', null],
    ['+02079460018', undefined, null],
    ['020 7946 0018', undefined, '02079460018'],
    ['(555) 010-2030', undefined, '5550102030'],
    ['tel:+44 (0)20 7946 0018', undefined, '+442079460018'],
    ['5550101 / 5550102', '+55501015550102', null],
    ['1-800-FLOWERS', undefined, null],
    ['*21#', undefined, null],
    ['123+456', undefined, null],
    ['00123456789012345', undefined, null],
    ['12', undefined, null],
    ['123?body=x', undefined, null],
  ])('chooses a dial target for %s', (value, normalized, expected) => {
    expect(dial(value, normalized)).toBe(expected);
  });
  it('uses the normalized form of saved phone numbers', () => {
    expect(contactRoutes([point('phone', '0044 20 7946 0018', 'phone_e164', '+442079460018')])).toEqual({
      call: [{ label: '0044 20 7946 0018', href: 'tel:+442079460018' }],
      message: [{ label: '0044 20 7946 0018', href: 'sms:+442079460018' }], email: []
    });
    expect(contactRoutes([point('phone', '(555) 010-2030', 'none', '+15550102030')]).call[0].href).toBe('tel:5550102030');
  });
  it('encodes email addresses and rejects malformed values', () => {
    expect(mailtoHref(' a+tag@example.com ')).toBe('mailto:a%2Btag@example.com');
    expect(mailtoHref('a?body=x@example.com')).toBe('mailto:a%3Fbody%3Dx@example.com');
    for (const value of ['not an address', 'a@@example.com', '@example.com', 'a@']) expect(mailtoHref(value)).toBeNull();
  });
  it('prefers saved points, deduplicates exact targets, and falls back to identifiers', () => {
    expect(contactRoutes([point('phone', '(555) 010-2030'), point('phone', '5550102030')], [identifier('email', 'a@example.com')])).toEqual({
      call: [{ label: '(555) 010-2030', href: 'tel:5550102030' }], message: [{ label: '(555) 010-2030', href: 'sms:5550102030' }], email: []
    });
    expect(contactRoutes([point('note', 'x')], [identifier('email', 'a@example.com')]).email).toEqual([{ label: 'a@example.com', href: 'mailto:a@example.com' }]);
    expect(contactRoutes()).toEqual({ call: [], message: [], email: [] });
  });
  it('labels each route with its number or address', () => {
    expect(contactRoutes([], [identifier('email', 'a@example.com', 'Alice <a@example.com>')])).toEqual({
      call: [], message: [], email: [{ label: 'a@example.com', href: 'mailto:a@example.com' }]
    });
  });
});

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
    ['+02079460018', '+02079460018', null],
    ['+02079460018', undefined, null],
    ['+0123456789', undefined, null],
    ['020 7946 0018', undefined, '02079460018'],
    ['5550102030', '', null],
    ['(555) 010-2030', '+15550102030', '+15550102030'],
    ['(555) 010-2030', undefined, '5550102030'],
    ['tel:+44 (0)20 7946 0018', undefined, '+442079460018'],
    ['5550101 / 5550102', '+55501015550102', null],
    ['1-800-FLOWERS', undefined, null],
    ['*21#', undefined, null],
    ['123+456', '+1234567', null],
    ['12', undefined, null],
    ['123 ext 4', undefined, null],
    ['123?body=x', undefined, null],
  ])('chooses a dial target for %s', (value, normalized, expected) => {
    expect(dial(value, normalized)).toBe(expected);
  });
  it('uses the normalized form of saved phone numbers', () => {
    expect(contactRoutes([point('phone', '0044 20 7946 0018', 'phone_e164', '+442079460018')])).toEqual({
      call: [{ label: '0044 20 7946 0018', href: 'tel:+442079460018' }],
      message: [{ label: '0044 20 7946 0018', href: 'sms:+442079460018' }], email: []
    });
    expect(contactRoutes([point('phone', '(555) 010-2030', 'phone_e164', '+15550102030')]).call[0].href).toBe('tel:+15550102030');
    expect(contactRoutes([point('phone', '(555) 010-2030', 'other', '+15550102030')]).call[0].href).toBe('tel:5550102030');
    for (const value of ['020 7946 0018', '+02079460018']) {
      expect(contactRoutes([point('phone', value, 'phone_e164', '+02079460018')])).toEqual({ call: [], message: [], email: [] });
    }
  });
  it('validates the length of the normalized dial target', () => {
    const value = '00123456789012345';
    expect(contactRoutes([point('phone', value, 'phone_e164', '+123456789012345')])).toEqual({
      call: [{ label: value, href: 'tel:+123456789012345' }],
      message: [{ label: value, href: 'sms:+123456789012345' }], email: []
    });
    expect(phone(value).call[0]?.href ?? null).toBeNull();
  });
  it('rejects phone fields containing multiple numbers', () => {
    const value = '5550101 / 5550102';
    expect(phone(value).call[0]?.href ?? null).toBeNull();
    expect(phone(value).message[0]?.href ?? null).toBeNull();
    expect(contactRoutes([point('phone', value, 'phone_e164', '+55501015550102')])).toEqual({ call: [], message: [], email: [] });
    expect(contactRoutes([], [identifier('phone', value)])).toEqual({ call: [], message: [], email: [] });
  });
  it('cleans phone numbers without changing their meaning', () => {
    expect(phone('tel:+44 (0)20 7946 0018').call[0]?.href ?? null).toBe('tel:+442079460018');
    expect(phone('(555) 010-2030').message[0]?.href ?? null).toBe('sms:5550102030');
    for (const value of ['1-800-FLOWERS', '123#456', '123*456', '123+456', '12', '123 ext 4', '123?body=x']) expect(phone(value).call[0]?.href ?? null).toBeNull();
  });
  it('encodes email addresses and rejects malformed values', () => {
    expect(mailtoHref(' a+tag@example.com ')).toBe('mailto:a%2Btag@example.com');
    expect(mailtoHref('a?body=x@example.com')).toBe('mailto:a%3Fbody%3Dx@example.com');
    for (const value of ['not an address', 'a@@example.com', '@example.com', 'a@']) expect(mailtoHref(value)).toBeNull();
  });
  it('prefers saved points, deduplicates exact targets, and falls back to identifiers', () => {
    expect(contactRoutes([], [identifier('phone', '+02079460018')])).toEqual({ call: [], message: [], email: [] });
    expect(contactRoutes([point('phone', '(555) 010-2030'), point('phone', '5550102030')], [identifier('email', 'a@example.com')])).toEqual({
      call: [{ label: '(555) 010-2030', href: 'tel:5550102030' }], message: [{ label: '(555) 010-2030', href: 'sms:5550102030' }], email: []
    });
    expect(contactRoutes([point('note', 'x')], [identifier('email', 'a@example.com')]).email).toEqual([{ label: 'a@example.com', href: 'mailto:a@example.com' }]);
    expect(contactRoutes()).toEqual({ call: [], message: [], email: [] });
  });
  it('labels each route with its number or address', () => {
    expect(contactRoutes([], [identifier('email', 'a@example.com', 'Alice <a@example.com>'), identifier('email', 'ba@example.com', 'Alice'), identifier('phone', '+15550102030', 'Alice'), identifier('phone', '+15550102040', '+1 555 010 2040')])).toEqual({
      call: [{ label: '+15550102030', href: 'tel:+15550102030' }, { label: '+15550102040', href: 'tel:+15550102040' }],
      message: [{ label: '+15550102030', href: 'sms:+15550102030' }, { label: '+15550102040', href: 'sms:+15550102040' }],
      email: [{ label: 'a@example.com', href: 'mailto:a@example.com' }, { label: 'ba@example.com', href: 'mailto:ba@example.com' }]
    });
  });
});

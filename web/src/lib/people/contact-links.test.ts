import { describe, expect, it } from 'vitest';
import type { PersonContactPoint, PersonIdentifier } from '../api/generated/models';
import { contactRoutes, mailtoHref, smsHref, telHref } from './contact-links';

const point = (address_kind: string, original_value: string) => ({ address_kind, original_value }) as PersonContactPoint;
const identifier = (type: string, value: string, display_value?: string) => ({ type, value, display_value }) as PersonIdentifier;

describe('contact links', () => {
  it('cleans phone numbers without changing their meaning', () => {
    expect(telHref('tel:+44 (0)20 7946 0018')).toBe('tel:+442079460018');
    expect(smsHref('(555) 010-2030')).toBe('sms:5550102030');
    for (const value of ['1-800-FLOWERS', '123#456', '123*456', '123+456', '12', '123 ext 4', '123?body=x']) expect(telHref(value)).toBeNull();
  });
  it('encodes email addresses and rejects malformed values', () => {
    expect(mailtoHref(' a+tag@example.com ')).toBe('mailto:a%2Btag@example.com');
    expect(mailtoHref('a?body=x@example.com')).toBe('mailto:a%3Fbody%3Dx@example.com');
    for (const value of ['not an address', 'a@@example.com', '@example.com', 'a@']) expect(mailtoHref(value)).toBeNull();
  });
  it('combines saved points with archived identifiers and deduplicates destinations', () => {
    expect(contactRoutes([point('phone', '(555) 010-2030'), point('phone', '5550102030'), point('email', 'one@example.com')], [identifier('phone', '5550102030'), identifier('email', 'One@Example.com'), identifier('email', 'two@example.com')])).toEqual({
      call: [{ label: '(555) 010-2030', href: 'tel:5550102030' }], message: [{ label: '(555) 010-2030', href: 'sms:5550102030' }],
      email: [{ label: 'one@example.com', href: 'mailto:one@example.com' }, { label: 'two@example.com', href: 'mailto:two@example.com' }]
    });
    expect(contactRoutes([point('phone', '555 010 2030')], [identifier('email', 'a@example.com')]).email).toEqual([{ label: 'a@example.com', href: 'mailto:a@example.com' }]);
    expect(contactRoutes()).toEqual({ call: [], message: [], email: [] });
  });
  it('labels each route with its number or address', () => {
    expect(contactRoutes([], [identifier('email', 'a@example.com', 'Alice <a@example.com>'), identifier('email', 'b@example.com', 'Alice'), identifier('phone', '+15550102030', 'Alice'), identifier('phone', '+15550102040', '+1 555 010 2040')])).toEqual({
      call: [{ label: 'Alice (+15550102030)', href: 'tel:+15550102030' }, { label: '+1 555 010 2040', href: 'tel:+15550102040' }],
      message: [{ label: 'Alice (+15550102030)', href: 'sms:+15550102030' }, { label: '+1 555 010 2040', href: 'sms:+15550102040' }],
      email: [{ label: 'Alice <a@example.com>', href: 'mailto:a@example.com' }, { label: 'Alice (b@example.com)', href: 'mailto:b@example.com' }]
    });
  });
});

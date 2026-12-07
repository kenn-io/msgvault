import type { PersonContactPoint, PersonIdentifier } from '../api/generated/models';

export interface ContactRoute { label: string; href: string }
export interface ContactRoutes { call: ContactRoute[]; message: ContactRoute[]; email: ContactRoute[] }

function phoneValue(value: string): string | null {
  const raw = value.trim().replace(/^tel:/i, '').replace(/^(\+\d{1,3})\s*\(0\)/, '$1');
  if (/[^\d+\s()./-]/.test(raw)) return null;
  const cleaned = raw.replace(/[\s()./-]/g, '');
  return /^\+?\d{3,15}$/.test(cleaned) ? cleaned : null;
}

export function telHref(value: string): string | null {
  const phone = phoneValue(value);
  return phone ? `tel:${phone}` : null;
}

export function smsHref(value: string): string | null {
  const phone = phoneValue(value);
  return phone ? `sms:${phone}` : null;
}

export function mailtoHref(value: string): string | null {
  const email = value.trim();
  return /^[^@\s]+@[^@\s]+$/.test(email) ? `mailto:${encodeURIComponent(email).replace('%40', '@')}` : null;
}

function routeLabel(kind: string, value: string, display?: string): string {
  const shown = display?.trim();
  if (!shown) return value.trim();
  const same = kind === 'phone' ? phoneValue(shown) === phoneValue(value) : shown.toLowerCase().includes(value.trim().toLowerCase());
  return same ? shown : `${shown} (${value.trim()})`;
}

export function contactRoutes(points?: PersonContactPoint[], identifiers?: PersonIdentifier[]): ContactRoutes {
  const routes: ContactRoutes = { call: [], message: [], email: [] };
  const saved = points?.filter(point => point.address_kind === 'phone' || point.address_kind === 'email') ?? [];
  const values = saved.length ? saved.map(point => ({ kind: point.address_kind, value: point.original_value, label: point.original_value })) :
    (identifiers ?? []).map(identifier => ({ kind: identifier.type, value: identifier.value, label: routeLabel(identifier.type, identifier.value, identifier.display_value) }));
  function add(list: ContactRoute[], label: string, href: string | null): void {
    if (href && !list.some(route => route.href === href)) list.push({ label, href });
  }
  for (const { kind, value, label } of values) {
    if (kind === 'phone') {
      add(routes.call, label, telHref(value));
      add(routes.message, label, smsHref(value));
    } else if (kind === 'email') add(routes.email, label, mailtoHref(value));
  }
  return routes;
}

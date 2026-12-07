import type { PersonContactPoint, PersonIdentifier } from '../api/generated/models';

export interface ContactRoute { label: string; href: string }
export interface ContactRoutes { call: ContactRoute[]; message: ContactRoute[]; email: ContactRoute[] }

function dialTarget(value: string, normalized?: string): string | null {
  const raw = value.trim().replace(/^tel:/i, '').replace(/^(\+\d{1,3})\s*\(0\)/, '$1');
  if (!/^\+?[\d\s().-]+$/.test(raw)) return null;
  if (normalized !== undefined) return /^\+[1-9]\d{6,14}$/.test(normalized) ? normalized : null;
  const phone = raw.replace(/[\s().-]/g, '');
  return /^(\+[1-9]\d{2,14}|\d{3,15})$/.test(phone) ? phone : null;
}

function telHref(value: string, normalized?: string): string | null {
  const phone = dialTarget(value, normalized);
  return phone ? `tel:${phone}` : null;
}

function smsHref(value: string, normalized?: string): string | null {
  const phone = dialTarget(value, normalized);
  return phone ? `sms:${phone}` : null;
}

export function mailtoHref(value: string): string | null {
  const email = value.trim();
  return /^[^@\s]+@[^@\s]+$/.test(email) ? `mailto:${encodeURIComponent(email).replace('%40', '@')}` : null;
}

function routeValues(points?: PersonContactPoint[], identifiers?: PersonIdentifier[]) {
  const saved = points?.filter(p => p.address_kind === 'phone' || p.address_kind === 'email') ?? [];
  if (saved.length) {
    return saved.map(p => ({ kind: p.address_kind, value: p.original_value, normalized: p.normalization === 'phone_e164' ? p.normalized_value : undefined }));
  }
  return (identifiers ?? []).map(i => ({ kind: i.type, value: i.value, normalized: undefined }));
}

export function contactRoutes(points?: PersonContactPoint[], identifiers?: PersonIdentifier[]): ContactRoutes {
  const routes: ContactRoutes = { call: [], message: [], email: [] };
  function add(list: ContactRoute[], label: string, href: string | null): void {
    if (href && !list.some(route => route.href === href)) list.push({ label, href });
  }
  for (const { kind, value, normalized } of routeValues(points, identifiers)) {
    if (kind === 'phone') {
      add(routes.call, value, telHref(value, normalized));
      add(routes.message, value, smsHref(value, normalized));
    } else if (kind === 'email') add(routes.email, value, mailtoHref(value));
  }
  return routes;
}

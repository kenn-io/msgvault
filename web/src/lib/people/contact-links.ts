import type { PersonContactPoint, PersonIdentifier } from '../api/generated/models';

export interface ContactRoute { label: string; href: string }
export interface ContactRoutes { call: ContactRoute[]; message: ContactRoute[]; email: ContactRoute[] }

function dialTarget(value: string, normalized?: string, withExtension = false): string | null {
  const raw = value.trim().replace(/^tel:/i, '').replace(/^(\+\d{1,3})\s*\(0\)/, '$1');
  if (!/^\+?[\d\s().-]+$/.test(raw)) return null;
  if (normalized !== undefined) return /^\+[1-9]\d{6,14}$/.test(normalized) ? normalized : null;
  const phone = raw.replace(/[\s().-]/g, '');
  return /^(\+[1-9]\d{2,14}|\d{3,15})$/.test(phone) || (withExtension && /^00\d{3,15}$/.test(phone)) ? phone : null;
}

export function mailtoHref(value: string): string | null {
  const email = value.trim();
  return /^[^@\s]+@[^@\s]+$/.test(email) ? `mailto:${encodeURIComponent(email).replace('%40', '@')}` : null;
}

function routeValues(points?: PersonContactPoint[], identifiers?: PersonIdentifier[]) {
  const saved = points?.filter(p => p.address_kind === 'phone' || p.address_kind === 'email') ?? [];
  if (saved.length) {
    return saved.map(p => {
      const [head = '', ...params] = (p.uri ?? '').split(';')
        .map(part => part.replace(/%([0-7][0-9a-f])/gi, (_, hex) => String.fromCharCode(parseInt(hex, 16))));
      const param = (name: string) => params.find(x => x.toLowerCase().startsWith(`${name}=`))?.slice(name.length + 1);
      const subscriber = head.slice(4);
      const number = subscriber.startsWith('+') ? subscriber : `${param('phone-context') ?? ''}${subscriber}`;
      const ext = param('ext');
      const value = /^tel:/i.test(head) && number.replace(/[\s().-]/g, '') === p.original_value.replace(/[\s().-]/g, '') && /^\d+$/.test(ext ?? '')
        ? `tel:${number};ext=${ext}` : p.original_value;
      return { kind: p.address_kind, value, normalized: p.normalization === 'phone_e164' || p.normalization === 'by_address_kind' ? p.normalized_value : undefined };
    });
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
      const extension = value.trim().match(/^(tel:[^;]+)(;ext=(\d+))$/i);
      const phone = dialTarget(extension?.[1] ?? value, extension ? undefined : normalized, !!extension);
      if (phone) {
        const label = extension ? extension[1].slice(4) : value;
        add(routes.call, extension ? `${label} ext. ${extension[3]}` : label, `tel:${phone}${extension?.[2] ?? ''}`);
        add(routes.message, label, `sms:${phone}`);
      }
    } else if (kind === 'email') add(routes.email, value, mailtoHref(value));
  }
  return routes;
}

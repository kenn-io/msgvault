import type { PersonAddress, PersonAddressInputRequest } from '../api/generated/models';

export function postalAddressText(address: PersonAddress): string {
  return [...postalComponents(address), address.extended_components].filter(Boolean).join(', ')
    || address.free_text || address.original_value;
}

function postalComponents(address: PersonAddressInputRequest) {
  return [
    address.post_office_box, address.extended_address, address.street_address, address.locality,
    address.region, address.postal_code, address.country_name,
  ];
}

export function isGeneratedPostalOriginal(address: PersonAddressInputRequest): boolean {
  return address.original_value === postalComponents(address).join(';');
}

const suffixes = new Map([
  ['ave', 'avenue'], ['st', 'street'], ['rd', 'road'], ['blvd', 'boulevard'],
  ['dr', 'drive'], ['ln', 'lane'], ['ct', 'court'],
]);
const unitWords = new Set(['apt', 'apartment', 'unit', 'suite', 'ste', '#']);

function foldText(value = ''): string {
  return value.normalize('NFC').toLowerCase().replace(/\p{Pd}/gu, '-').replace(/[‘’ʼ]/gu, "'");
}

function tokens(value?: string): string[] {
  // Keep number separators, including in street numbers like 12-14 and 12/3.
  return foldText(value).replace(/#/g, ' # ').split(/[\s,;、]+/u)
    .map(word => word.replace(/^[^\p{L}\p{M}\p{N}#/-]+|[^\p{L}\p{M}\p{N}#/-]+$/gu, ''))
    .filter(Boolean);
}

// Keep the street/locality boundary even when both are in the street field.
function addressLine(text = '') {
  const parts: string[] = [];
  let unit = '';
  for (const segment of text.split(/[,;、]/)) {
    const words = tokens(segment);
    const start = words.findIndex(word => unitWords.has(word));
    if (start >= 0) {
      const size = words[start + 1] === '#' ? 3 : 2;
      // A leading #12 in "#12 Main St" may be the house number.
      if (start === 0 && words[start] === '#' && words.length > size) return;
      const value = words[start + size - 1];
      if (unit || !value || unitWords.has(value)) return;
      unit = value;
      words.splice(start, size);
      if (words.some(word => unitWords.has(word))) return;
    }
    if (!words.length) continue;
    const suffix = suffixes.get(words[words.length - 1]);
    if (!parts.length && suffix) words[words.length - 1] = suffix;
    parts.push(words.join(' '));
  }
  return { line: parts.join(', '), unit };
}

function postalKey(address: PersonAddressInputRequest): string | undefined {
  if (address.address_kind !== 'postal') return;
  const [box, extended, street, ...place] = postalComponents(address);
  const parsed = addressLine(street);
  if (!parsed || !/[\p{L}\p{N}]/u.test(parsed.line)) return;
  const extra = addressLine(extended);
  if (!extra || (extra.unit && (parsed.unit || extra.line))) return;
  const unit = parsed.unit || extra.unit;
  const location = place.map(value => tokens(value).join(' '));

  // The editor copies the street and the store joins seven fields.
  const original = address.original_value;
  const evidence = [address.free_text];
  if (original && original !== street && !isGeneratedPostalOriginal(address)) {
    if (original.includes(';')) return;
    evidence.push(original);
  }

  // Even digit-free labels can carry a unit, such as "Flat B".
  if (address.label && !/^(home|work)$/i.test(address.label.trim())) evidence.push(address.label);
  for (const text of evidence) {
    if (!text?.trim()) continue;
    const other = addressLine(text);
    if (!other || (other.unit && other.unit !== unit)) return;
    if (!other.line && other.unit) continue;
    if (other.line !== parsed.line && other.line !== [parsed.line, ...location].filter(Boolean).join(', ')) return;
  }

  // vCard extended components are positional, including empty slots and escapes.
  return JSON.stringify([
    tokens(box), extra.unit ? [] : tokens(extended), parsed.line, unit, ...location,
    foldText(address.extended_components).trim().replace(/\s+/g, ' '),
  ]);
}

function countryCode(address: PersonAddressInputRequest) {
  return address.country_code?.trim().toUpperCase();
}

export function findSavedPostalDuplicate(
  draft: PersonAddressInputRequest,
  saved: readonly PersonAddress[],
  excludeID?: number,
): PersonAddress | undefined {
  const key = postalKey(draft);
  if (!key) return;
  const code = countryCode(draft);
  const matches = saved.filter(row => {
    const savedCode = countryCode(row);
    return row.envelope.id !== excludeID && (!code || !savedCode || code === savedCode) && postalKey(row) === key;
  });
  if (!code && new Set(matches.map(countryCode).filter(Boolean)).size > 1) return;
  return matches[0];
}

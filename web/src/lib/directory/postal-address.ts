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

function takeUnit(words: string[], start: number): string {
  const size = words[start + 1] === '#' ? 3 : 2;
  const value = words[start + size - 1];
  if (!value || unitWords.has(value)) return '';
  words.splice(start, size);
  return value;
}

function expandSuffix(words: string[], length = words.length) {
  const suffix = suffixes.get(words[length - 1]);
  if (suffix) words[length - 1] = suffix;
}

// An alternate line may restate the street, unit, or full address. Check the
// identifier beside its designator, even if it also occurs as a house number.
function corroborates(text: string, street: string[], unit: string, place: string[]): boolean {
  const words = tokens(text);
  const start = words.findIndex(word => unitWords.has(word));
  if (start >= 0) {
    if (!unit || takeUnit(words, start) !== unit) return false;
    if (!words.length) return true;
  } else if (!words.some(word => /\p{N}/u.test(word))) {
    return true; // Descriptive labels such as "Home".
  }
  expandSuffix(words, street.length);
  const line = words.join(' ');
  return line === street.join(' ') || line === [...street, ...place].join(' ');
}

function postalKey(address: PersonAddressInputRequest): string | undefined {
  if (address.address_kind !== 'postal') return;
  const components = postalComponents(address);
  const [box, extended, street, ...place] = components.map(tokens);

  // Lift a single trailing unit, or a unit occupying the entire extended field.
  const streetUnit = street.findIndex(word => unitWords.has(word));
  const extendedUnit = extended.findIndex(word => unitWords.has(word));
  let unit = '';
  if (streetUnit >= 0) {
    unit = takeUnit(street, streetUnit);
    if (!unit || street.length !== streetUnit || extendedUnit >= 0) return;
  } else if (extendedUnit >= 0) {
    unit = takeUnit(extended, extendedUnit);
    if (!unit || extended.length) return;
  }
  if (!street.some(word => /[\p{L}\p{N}]/u.test(word))) return;
  expandSuffix(street);

  // The editor copies the street. The store defaults to seven positional fields.
  const original = address.original_value;
  const lines = [address.label, address.free_text];
  if (original && original !== address.street_address && original !== components.join(';')) {
    if (original.includes(';')) return;
    lines.push(original);
  }
  for (const line of lines) {
    if (line && !corroborates(line, street, unit, place.flat())) return;
  }

  // vCard extended components are positional, including empty slots and escapes.
  return JSON.stringify([
    box, extended, street, unit, ...place,
    foldText(address.extended_components).trim().replace(/\s+/g, ' '),
  ]);
}

export function findSavedPostalDuplicate(
  draft: PersonAddressInputRequest,
  saved: readonly PersonAddress[],
  excludeID?: number,
): PersonAddress | undefined {
  const key = postalKey(draft);
  if (!key) return;
  const code = draft.country_code?.trim().toUpperCase();
  return saved.find(row => {
    const savedCode = row.country_code?.trim().toUpperCase();
    return row.envelope.id !== excludeID && (!code || !savedCode || code === savedCode) && postalKey(row) === key;
  });
}

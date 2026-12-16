import type { PersonAddress, PersonAddressInputRequest } from '../api/generated/models';

export function postalAddressText(address: PersonAddress): string {
  return [
    address.post_office_box, address.extended_address, address.street_address, address.locality,
    address.region, address.postal_code, address.country_name, address.extended_components,
  ].filter(Boolean).join(', ') || address.free_text || address.original_value;
}

const suffixes = new Map([
  ['ave', 'avenue'], ['st', 'street'], ['rd', 'road'], ['blvd', 'boulevard'],
  ['dr', 'drive'], ['ln', 'lane'], ['ct', 'court'],
]);
const unitWords = new Set(['apt', 'apartment', 'unit', 'suite', 'ste', '#']);

function foldText(value = ''): string {
  // Marks such as Japanese dakuten distinguish letters. Only fold Latin accents.
  return value.normalize('NFKD').replace(/(\p{Script=Latin})\p{M}+/gu, '$1').normalize('NFC')
    .toLowerCase().replace(/\p{Pd}/gu, '-').replace(/[‘’ʼ]/gu, "'");
}

function tokens(value?: string): string[] {
  // Keep number separators, including in street numbers like 12-14 and 12/3.
  return foldText(value).split(/[\s,;、]+/u)
    .map(word => word.replace(/^[^\p{L}\p{M}\p{N}#/-]+|[^\p{L}\p{M}\p{N}#/-]+$/gu, ''))
    .flatMap(word => word.startsWith('#') ? ['#', word.slice(1)] : [word])
    .filter(Boolean);
}

function takeUnit(words: string[], start: number): string {
  const group = words.slice(start);
  const value = group.at(-1);
  if (!value || unitWords.has(value)) return '';
  if (group.length !== 2 && !(group.length === 3 && group[1] === '#')) return '';
  words.splice(start);
  return value;
}

function postalKey(address: PersonAddressInputRequest): string | undefined {
  if (address.address_kind !== 'postal') return;
  const street = tokens(address.street_address);
  const extended = tokens(address.extended_address);
  const fields = [address.post_office_box, address.locality, address.region, address.postal_code, address.country_name]
    .map(tokens);
  // Labels and free text can carry a unit or floor missing from the structured fields.
  if (address.label || address.free_text) {
    const known = new Set([...street, ...extended, ...fields.flat(), ...tokens(address.extended_components)]);
    for (const word of [...tokens(address.label), ...tokens(address.free_text)]) {
      if ((unitWords.has(word) || /\p{N}/u.test(word)) && !known.has(word)) return;
    }
  }

  // Lift a single trailing unit, or a unit occupying the entire extended field.
  // Leave ambiguous groups in their original fields for literal comparison.
  const streetUnit = street.findIndex(word => unitWords.has(word));
  const extendedUnit = extended.findIndex(word => unitWords.has(word));
  let unit = '';
  if (streetUnit >= 0 && extendedUnit < 0) unit = takeUnit(street, streetUnit);
  if (streetUnit < 0 && extendedUnit === 0) unit = takeUnit(extended, 0);
  if (!street.some(word => /[\p{L}\p{N}]/u.test(word))) return;
  const last = street.length - 1;
  street[last] = suffixes.get(street[last]) ?? street[last];

  // vCard extended components are positional, including empty slots and escapes.
  return JSON.stringify([
    street, unit, extended, ...fields, address.country_code?.trim().toUpperCase() ?? '',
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
  return saved.find(row => row.envelope.id !== excludeID && postalKey(row) === key);
}

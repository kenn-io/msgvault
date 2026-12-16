import { describe, expect, it } from 'vitest';
import type { PersonAddress } from '../api/generated/models';
import { findSavedPostalDuplicate, postalAddressText } from './postal-address';

const when = '2026-08-01T00:00:00Z';
const address: PersonAddress = {
  address_kind: 'postal', person_id: 7, street_address: '12 Maple Ave', original_value: '12 Maple Ave',
  envelope: { id: 11, ordinal: 0, source: 'user', created_at: when, updated_at: when, vcard: {} },
};

describe('findSavedPostalDuplicate', () => {
  it.each([
    ['12 Maple Ave, Apt 4', '12 Maple Avenue, Unit 4'],
    ['12 Maple Ave #4', '12 Maple Ave Apt 4'],
    ['12 Maple Ave Apt #4', '12 Maple Ave Apartment 4'],
    [' 12   MÁPLE AVE.,  Ste. 4 ', '12 Maple Avenue Suite 4'],
    ['12–14 O’Neil Rd.', "12-14 O'Neil Road"],
    ['12 УЛИЦА   Пример', '12 улица пример'],
  ])('matches %s with %s', (draft, saved) => {
    const row = { ...address, street_address: saved };
    expect(findSavedPostalDuplicate({ ...address, street_address: draft }, [row])).toBe(row);
  });

  it('matches a split unit and ignores a descriptive label and accounted-for free text', () => {
    const row = { ...address, extended_address: 'Apt 4', label: 'Home', free_text: '12 Maple Ave, Apt 4', country_code: 'us' };
    const draft = { ...address, street_address: '12 Maple Avenue, Unit 4', country_code: ' US ' };
    expect(findSavedPostalDuplicate(draft, [row])).toBe(row);
    expect(findSavedPostalDuplicate(row, [draft])).toBe(draft);
  });

  it.each([
    ['street_address', '12 Maple Ave Apt 4', '12 Maple Ave Unit 5'],
    ['street_address', '12 Maple Ave Apt 4', '12 Maple Ave'],
    ['street_address', '12 Maple Ave', '14 Maple Ave'],
    ['street_address', '12-14 Maple Ave', '1214 Maple Ave'],
    ['street_address', '12-14 Maple Ave', '12 14 Maple Ave'],
    ['street_address', '12/3 Maple Ave', '12-3 Maple Ave'],
    ['street_address', '12½ Maple Ave', '1212 Maple Ave'],
    ['street_address', '12 か', '12 が'],
    ['street_address', '12 क', '12 का'],
    ['postal_code', '12345', '12346'],
    ['postal_code', '12 345', '12345'],
    ['postal_code', '12345-6789', '123456789'],
    ['locality', 'Testville', 'Example City'],
    ['locality', 'Testville', ''],
    ['region', 'CA', 'California'],
    ['country_name', 'USA', 'Canada'],
    ['country_code', 'US', 'CA'],
    ['country_code', 'US', ''],
    ['post_office_box', 'PO Box 4', 'PO Box 5'],
    ['extended_address', 'Apt 4', ''],
    ['extended_address', 'Building A', 'Building B'],
    ['extended_components', ';;;;;;;4', ';;;;;;;;4'],
    ['extended_components', 'A\\;B', 'A;B'],
    ['label', 'Apt 4', ''],
    ['label', 'Unit A', ''],
    ['free_text', 'Apt 4', ''],
    ['free_text', 'Floor 3', ''],
    ['address_kind', 'birth_place', 'postal'],
    ['address_kind', 'death_place', 'postal'],
  ])('keeps different %s values separate in either direction (%j and %j)', (field, a, b) => {
    const first = { ...address, [field]: a };
    const second = { ...address, [field]: b };
    expect(findSavedPostalDuplicate(first, [second])).toBeUndefined();
    expect(findSavedPostalDuplicate(second, [first])).toBeUndefined();
  });

  it('leaves a second unit in place', () => {
    const row = { ...address, extended_address: 'Apt 4' };
    expect(findSavedPostalDuplicate({ ...row, street_address: '12 Maple Ave Unit 4' }, [row])).toBeUndefined();
  });

  it('requires a street even when the free text matches', () => {
    const row = { ...address, street_address: '', free_text: 'Maple Avenue' };
    expect(findSavedPostalDuplicate(row, [row])).toBeUndefined();
  });

  it('takes the first match in profile order after excluding the edited row', () => {
    const other = { ...address, envelope: { ...address.envelope, id: 12 } };
    expect(findSavedPostalDuplicate(address, [address, other])).toBe(address);
    expect(findSavedPostalDuplicate(address, [address, other], 11)).toBe(other);
  });
});

it('displays free text then the original value when no components are available', () => {
  const row = { ...address, street_address: '' };
  expect(postalAddressText({ ...row, free_text: 'Maple Avenue' })).toBe('Maple Avenue');
  expect(postalAddressText(row)).toBe('12 Maple Ave');
});

import { describe, expect, it } from 'vitest';
import { envelope, postalAddress as postal } from './entity-fixtures.test-support';
import { findSavedPostalDuplicate, postalAddressText } from './postal-address';

const completeAddress = '12 Maple Ave, Apt 4, Exampleville';

describe('findSavedPostalDuplicate', () => {
  it.each([
    ['12 Maple Ave, Apt 4', '12 Maple Avenue, Unit 4'],
    [completeAddress, completeAddress],
    ['12 Maple Ave #4', '12 Maple Ave Apt 4'],
    ['12 Maple Ave Apt #4', '12 Maple Ave Apartment 4'],
    ['12 Maple Ave Apt#4', '12 Maple Avenue Unit 4'],
    [' 12   MAPLE AVE.,  Ste. 4 ', '12 Maple Avenue Suite 4'],
    ['12 Maple Ave Apt A\u030A', '12 Maple Avenue Unit Å'],
    ['12–14 O’Neil Rd.', "12-14 O'Neil Road"],
  ])('matches %s with %s', (a, b) => {
    const first = postal(a);
    const second = postal(b);
    expect(findSavedPostalDuplicate(first, [second])).toBe(second);
    expect(findSavedPostalDuplicate(second, [first])).toBe(first);
  });

  it.each([
    ['12 Maple Ave', 'Home'],
    [';Apt 4;12 Maple Ave;;;12345;USA', 'Unit 4'],
    ['12 Maple Avenue, Unit 4', '12 Maple Ave Apt#4, 12345, USA'],
  ])('matches a split unit with original value %s and label %s', (original_value, label) => {
    const row = {
      ...postal(), extended_address: 'Apt 4', label, free_text: '12 Maple Avenue, Unit 4',
      country_code: 'US', country_name: 'USA', postal_code: '12345', original_value,
    };
    const draft = { ...postal('12 Maple Avenue, Unit 4'), country_name: 'USA', postal_code: '12345' };
    expect(findSavedPostalDuplicate(draft, [row])).toBe(row);
    expect(findSavedPostalDuplicate(row, [draft])).toBe(draft);
  });

  it.each([
    ['label', '4', '12 Maple Ave Apt 12'],
    ['free_text', 'A', '12 Maple Ave Apt B'],
    ['original_value', '4', '12 Maple Ave #12'],
    ['original_value', '4', ';Apt 12;12 Maple Ave;;;;'],
  ])('rejects conflicting unit %s evidence for unit %s (%s)', (field, unit, text) => {
    const first = postal(`12 Maple Ave Apt ${unit}`);
    const second = { ...first, [field]: text };
    expect(findSavedPostalDuplicate(first, [second])).toBeUndefined();
    expect(findSavedPostalDuplicate(second, [first])).toBeUndefined();
  });

  it.each([
    ['street_address', '12 Maple Ave Apt 4', '12 Maple Ave Unit 5'],
    ['street_address', completeAddress, '12 Maple Ave, Apt 5, Exampleville'],
    ['street_address', completeAddress, '12 Maple Ave, Apt 4, Example City'],
    ['street_address', '12 Maple Ave Apt 4', '12 Maple Ave'],
    ['street_address', '12 Maple Ave', '14 Maple Ave'],
    ['street_address', '12-14 Maple Ave', '1214 Maple Ave'],
    ['street_address', '12/3 Maple Ave', '12-3 Maple Ave'],
    ['street_address', '12 Maple Ave Unit A', '12 Maple Ave Unit Å'],
    ['street_address', '12 か', '12 が'],
    ['postal_code', '12345', '12346'],
    ['postal_code', '12 345', '12345'],
    ['postal_code', '12345-6789', '123456789'],
    ['locality', 'Testville', 'Example City'],
    ['locality', 'Testville', ''],
    ['region', 'CA', 'California'],
    ['country_name', 'USA', 'Canada'],
    ['country_code', 'US', 'CA'],
    ['post_office_box', 'PO Box 4', 'PO Box 5'],
    ['extended_address', 'Apt 4', ''],
    ['extended_address', 'Building A', 'Building B'],
    ['extended_components', ';;;;;;;4', ';;;;;;;;4'],
    ['extended_components', ';;;;;;;A；4', ';;;;;;;A;4'],
    ['label', 'Apt 4', ''],
    ['label', 'Unit A', ''],
    ['free_text', 'Apt 4', ''],
    ['free_text', 'Floor 3', ''],
    ['free_text', 'Flat B', ''],
    ['original_value', 'Flat B', '12 Maple Ave'],
    ['original_value', '12 Maple Ave Apt 4', '12 Maple Ave'],
    ['address_kind', 'birth_place', 'postal'],
    ['address_kind', 'death_place', 'postal'],
  ])('keeps different %s values separate in either direction (%j and %j)', (field, a, b) => {
    const first = field === 'street_address' ? postal(a) : { ...postal(), [field]: a };
    const second = field === 'street_address' ? postal(b) : { ...postal(), [field]: b };
    expect(findSavedPostalDuplicate(first, [second])).toBeUndefined();
    expect(findSavedPostalDuplicate(second, [first])).toBeUndefined();
  });

  it.each([{ postal_code: '12345' }, { free_text: 'Flat B' }, { label: 'Unit 5' }])(
    'checks other fields even when the complete street line matches (%j)', overrides => {
      const first = postal(completeAddress);
      const second = postal(completeAddress, overrides);
      expect(findSavedPostalDuplicate(first, [second])).toBeUndefined();
      expect(findSavedPostalDuplicate(second, [first])).toBeUndefined();
    },
  );

  it('requires a country code to choose between otherwise matching countries', () => {
    const us = postal('12 Maple Ave', { country_code: 'US' });
    const ca = postal('12 Maple Ave', { country_code: 'CA', envelope: envelope(12) });
    expect(findSavedPostalDuplicate(postal(), [us, ca])).toBeUndefined();
    expect(findSavedPostalDuplicate(postal(), [ca, us])).toBeUndefined();
    expect(findSavedPostalDuplicate(us, [ca, us])).toBe(us);
    expect(findSavedPostalDuplicate(ca, [us, ca])).toBe(ca);
  });

  it('declines a street with a second unit in the extended address', () => {
    const row = { ...postal(), extended_address: 'Apt 4' };
    const ambiguous = { ...postal('12 Maple Ave Unit 4'), extended_address: 'Apt 4' };
    expect(findSavedPostalDuplicate(ambiguous, [row])).toBeUndefined();
  });

  it('requires a street even when the free text matches', () => {
    const row = { ...postal(''), free_text: 'Maple Avenue' };
    expect(findSavedPostalDuplicate(row, [row])).toBeUndefined();
  });

  it('takes the first match in profile order after excluding the edited row', () => {
    const address = postal();
    const other = { ...address, envelope: envelope(12) };
    expect(findSavedPostalDuplicate(address, [address, other])).toBe(address);
    expect(findSavedPostalDuplicate(address, [address, other], 11)).toBe(other);
  });
});

it('displays free text then the original value when no components are available', () => {
  const row = { ...postal(), street_address: '' };
  expect(postalAddressText({ ...row, free_text: 'Maple Avenue' })).toBe('Maple Avenue');
  expect(postalAddressText(row)).toBe('12 Maple Ave');
});

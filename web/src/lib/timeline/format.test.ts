import { afterEach, describe, expect, it, vi } from 'vitest';
import { addDays, allDayLastDate, civilDateLabel, clock, clockRange, dateLabel, dateTimeLabel, dayHeading, localDate, timeZoneName, windowLabel } from './format';

// Node separates the time from AM/PM with a narrow no-break space.
const plain = (text: string) => text.replace(/\s/g, ' ');

// Makes the browser's default locale `locale`, as on a device set to it.
function useBrowserLocale(locale: string): void {
  const Native = Intl.DateTimeFormat;
  vi.spyOn(Intl, 'DateTimeFormat').mockImplementation(function (requested?: string | string[], options?: Intl.DateTimeFormatOptions) {
    return new Native(requested ?? locale, options);
  } as typeof Intl.DateTimeFormat);
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe('timeline formatting', () => {
  it.each(['th-TH', 'ar-EG', 'fa-IR'])('computes ISO dates in a %s browser and leaves its labels localized', (locale) => {
    useBrowserLocale(locale);
    // Thai and Persian calendars count other years, and Arabic and Persian write other digits.
    expect(localDate('2026-10-22T03:30:00Z', 'America/Chicago')).toBe('2026-10-21');
    expect(addDays(localDate('2026-10-22T15:00:00Z', 'UTC'), 1)).toBe('2026-10-23');
    const label = dateLabel('2026-10-22T15:00:00Z', 'UTC', '2026-10-22T15:00:00Z');
    expect(label).toBe(new Intl.DateTimeFormat(locale, { timeZone: 'UTC', month: 'short', day: 'numeric' }).format(new Date('2026-10-22T15:00:00Z')));
    expect(label).not.toBe('Oct 22');
  });

  it('pads years below 1000 so the date stays valid', () => {
    expect(localDate('0999-10-22T10:00:00Z', 'UTC')).toBe('0999-10-22');
  });

  it('names a zone the way a person would', () => {
    expect(timeZoneName('UTC')).toBe('UTC');
    expect(timeZoneName('America/Chicago', '2026-10-22T15:00:00Z')).toBe('Central Time');
    expect(timeZoneName('Not/A_Zone')).toBe('Not/A_Zone');
  });

  it('reads instants in the archive zone, not the browser zone', () => {
    expect(localDate('2026-10-22T03:30:00Z', 'America/Chicago')).toBe('2026-10-21');
    expect(plain(clock('2026-10-22T03:30:00Z', 'America/Chicago'))).toBe('10:30 PM');
    expect(plain(dateTimeLabel('2026-10-22T03:30:00Z', 'America/Chicago', '2026-10-22T15:00:00Z'))).toBe('Oct 21, 10:30 PM');
    expect(dateLabel('2026-10-22T03:30:00Z', 'America/Chicago', '2026-10-22T15:00:00Z')).toBe('Oct 21');
  });

  it('falls back to UTC for a zone the browser does not know', () => {
    expect(plain(clock('2026-10-22T03:30:00Z', 'Not/A_Zone'))).toBe('3:30 AM');
  });

  it('gives a meeting its end time when the end is later than the start', () => {
    expect(plain(clockRange('2026-10-22T14:00:00Z', '2026-10-22T14:30:00Z', 'UTC'))).toBe('2:00 – 2:30 PM');
    expect(plain(clockRange('2026-10-22T11:30:00Z', '2026-10-22T12:15:00Z', 'UTC'))).toBe('11:30 AM – 12:15 PM');
    expect(plain(clockRange('2026-10-22T14:00:00Z', '2026-10-22T14:00:00Z', 'UTC'))).toBe('2:00 PM');
    expect(plain(clockRange('2026-10-22T14:00:00Z', undefined, 'UTC'))).toBe('2:00 PM');
  });

  it('names the year only when it is not the current one', () => {
    expect(civilDateLabel('2026-10-22', '2026')).toBe('Oct 22');
    expect(civilDateLabel('2025-10-22', '2026')).toBe('Oct 22, 2025');
    expect(dayHeading('2026-10-22', '2026')).toBe('Thursday, Oct 22');
    expect(dayHeading('2025-10-22', '2026')).toBe('Wednesday, Oct 22, 2025');
    expect(dateLabel('2025-12-31T23:00:00Z', 'UTC', '2026-01-01T00:00:00Z')).toBe('Dec 31, 2025');
  });

  it('labels a window as one day or a range', () => {
    expect(windowLabel('2026-10-22', '2026-10-22')).toBe('Thursday, October 22, 2026');
    expect(plain(windowLabel('2026-10-21', '2026-10-22'))).toBe('Oct 21 – 22, 2026');
    expect(plain(windowLabel('2026-12-31', '2027-01-01'))).toBe('Dec 31, 2026 – Jan 1, 2027');
  });

  it('does calendar arithmetic without a time zone', () => {
    expect(addDays('2026-03-08', 1)).toBe('2026-03-09');
    expect(addDays('2026-01-01', -1)).toBe('2025-12-31');
    expect(addDays('not a date', 1)).toBe('');
    // A calendar end date is the day after the last one.
    expect(allDayLastDate('2026-10-22', '2026-10-23')).toBe('2026-10-22');
    expect(allDayLastDate('2026-10-22', '2026-10-25')).toBe('2026-10-24');
    expect(allDayLastDate('2026-10-22', undefined)).toBe('2026-10-22');
  });
});

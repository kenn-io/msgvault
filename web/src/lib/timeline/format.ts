// Timeline times are shown in the archive's configured zone, which the daemon
// reports with every result, so a row reads the same in any browser.

// Dates the code computes with are ISO: Gregorian years in Latin digits, whatever
// calendar and digits the browser's locale displays.
const ISO_LOCALE = 'en-u-ca-gregory-nu-latn';

function formatter(options: Intl.DateTimeFormatOptions, timezone: string, locale: string | undefined = undefined): Intl.DateTimeFormat {
  try {
    return new Intl.DateTimeFormat(locale, { ...options, timeZone: timezone });
  } catch {
    return new Intl.DateTimeFormat(locale, { ...options, timeZone: 'UTC' });
  }
}

function instant(value: string | undefined): Date | undefined {
  if (!value) return undefined;
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? undefined : date;
}

function civil(dateOnly: string): Date | undefined {
  return /^\d{4}-\d{2}-\d{2}$/.test(dateOnly) ? instant(`${dateOnly}T00:00:00Z`) : undefined;
}

const CLOCK: Intl.DateTimeFormatOptions = { hour: 'numeric', minute: '2-digit' };

/** The local calendar date of an instant, as YYYY-MM-DD. */
export function localDate(value: string, timezone: string): string {
  const date = instant(value);
  if (!date) return '';
  const parts = formatter({ year: 'numeric', month: '2-digit', day: '2-digit' }, timezone, ISO_LOCALE).formatToParts(date);
  const part = (type: string) => parts.find((item) => item.type === type)?.value ?? '';
  return `${part('year').padStart(4, '0')}-${part('month')}-${part('day')}`;
}

export function addDays(dateOnly: string, delta: number): string {
  const date = civil(dateOnly);
  if (!date) return '';
  date.setUTCDate(date.getUTCDate() + delta);
  return date.toISOString().slice(0, 10);
}

/** "9:00 AM". */
export function clock(value: string, timezone: string): string {
  const date = instant(value);
  return date ? formatter(CLOCK, timezone).format(date) : '';
}

/** "9:00 – 9:30 AM", or the start alone when the end is missing or not later. */
export function clockRange(start: string, end: string | undefined, timezone: string): string {
  const from = instant(start);
  const to = instant(end);
  if (!from) return '';
  if (!to || to.getTime() <= from.getTime()) return clock(start, timezone);
  return formatter(CLOCK, timezone).formatRange(from, to);
}

function dateOptions(year: boolean, weekday = false): Intl.DateTimeFormatOptions {
  return { month: 'short', day: 'numeric', ...(year ? { year: 'numeric' } : {}), ...(weekday ? { weekday: 'long' } : {}) };
}

/** "Oct 22" for a calendar date, with the year unless it is `currentYear`. */
export function civilDateLabel(dateOnly: string, currentYear = ''): string {
  const date = civil(dateOnly);
  if (!date) return dateOnly;
  return formatter(dateOptions(dateOnly.slice(0, 4) !== currentYear), 'UTC').format(date);
}

/** "Thursday, Oct 22" for a day heading. */
export function dayHeading(dateOnly: string, currentYear = ''): string {
  const date = civil(dateOnly);
  if (!date) return dateOnly;
  return formatter(dateOptions(dateOnly.slice(0, 4) !== currentYear, true), 'UTC').format(date);
}

/** "Oct 21 – 22, 2026" for a window, or one day's heading when it spans a single day. */
export function windowLabel(from: string, to: string): string {
  const start = civil(from);
  const end = civil(to);
  if (!start || !end) return from === to ? from : `${from} – ${to}`;
  if (from === to) return formatter({ ...dateOptions(true, true), month: 'long' }, 'UTC').format(start);
  return formatter(dateOptions(true), 'UTC').formatRange(start, end);
}

/** "Oct 22" for an instant, with the year unless it falls in `now`'s year. */
export function dateLabel(value: string, timezone: string, now = ''): string {
  const day = localDate(value, timezone);
  return day ? civilDateLabel(day, localDate(now, timezone).slice(0, 4)) : '';
}

/** "Oct 22, 9:00 AM". */
export function dateTimeLabel(value: string, timezone: string, now = ''): string {
  const date = instant(value);
  if (!date) return '';
  const year = localDate(value, timezone).slice(0, 4) !== localDate(now, timezone).slice(0, 4);
  return formatter({ ...dateOptions(year), ...CLOCK }, timezone).format(date);
}

/**
 * The last day of an all-day meeting. Calendar end dates are exclusive, so a
 * one-day event ends the day after it starts.
 */
export function allDayLastDate(startDate: string, endDate: string | undefined): string {
  if (!endDate || endDate <= startDate) return startDate;
  const last = addDays(endDate, -1);
  return last > startDate ? last : startDate;
}

/** The browser's own zone, or '' when it cannot be read. */
export function browserTimeZone(): string {
  try {
    return new Intl.DateTimeFormat().resolvedOptions().timeZone ?? '';
  } catch {
    return '';
  }
}

/** "Central Time" for a zone, or its identifier when the browser has no name for it. */
export function timeZoneName(timezone: string, at = ''): string {
  if (timezone === 'UTC' || timezone === 'Etc/UTC') return 'UTC';
  try {
    const parts = new Intl.DateTimeFormat(undefined, { timeZone: timezone, timeZoneName: 'longGeneric' }).formatToParts(instant(at) ?? new Date());
    return parts.find((part) => part.type === 'timeZoneName')?.value || timezone;
  } catch {
    return timezone;
  }
}

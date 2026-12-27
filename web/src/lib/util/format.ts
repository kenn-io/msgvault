import { civilDateLabel } from '../timeline/format';
import type { CalendarProjection } from '../api/generated/models';

export function allDayDate(calendar?: CalendarProjection): string | undefined {
  return calendar?.all_day ? calendar.start ?? undefined : undefined;
}

export function messageCount(count: number): string {
  return `${count.toLocaleString()} ${count === 1 ? 'message' : 'messages'}`;
}

export function formatOffset(ms: number): string {
  const seconds = Math.floor(ms / 1000);
  return `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, '0')}`;
}

export function formatTranscriptOrigin(origin: 'supplied' | 'generated' | undefined): string {
  return origin === 'generated' ? 'Generated transcript' : 'Provider transcript';
}

export function formatBytes(value: number): string {
  if (value < 1024) return `${value} B`;
  if (value < 1023.5 * 1024) return `${Math.round(value / 1024)} KB`;
  if (value < 1023.95 * 1024 * 1024) return `${(value / (1024 * 1024)).toFixed(1)} MB`;
  if (value < 1023.95 * 1024 * 1024 * 1024) return `${(value / (1024 * 1024 * 1024)).toFixed(1)} GB`;
  return `${(value / (1024 * 1024 * 1024 * 1024)).toFixed(1)} TB`;
}

export function formatDateTime(value: string | null | undefined, timeStyle: 'short' | 'long' = 'short'): string {
  if (!value) return 'Not available';
  const date = new Date(value);
  if (!Number.isFinite(date.getTime())) return 'Not available';
  return new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle }).format(date);
}

export function formatShortDate(value: string, allDay?: string): string {
  if (allDay) return civilDateLabel(allDay, String(new Date().getFullYear()));
  const date = new Date(value);
  if (Number.isNaN(date.valueOf())) return value;
  return new Intl.DateTimeFormat(undefined, {
    month: 'short', day: 'numeric', year: date.getFullYear() === new Date().getFullYear() ? undefined : 'numeric'
  }).format(date);
}

// "Nov 3, 9:00 AM": the short date, with the year only outside this year, then the time.
export function formatShortDateTime(value: string, allDay?: string): string {
  if (allDay) return formatShortDate(value, allDay);
  const date = new Date(value);
  if (Number.isNaN(date.valueOf())) return value;
  return `${formatShortDate(value)}, ${new Intl.DateTimeFormat(undefined, { timeStyle: 'short' }).format(date)}`;
}

const RELATIVE_UNITS: ReadonlyArray<readonly [Intl.RelativeTimeFormatUnit, number]> = [
  ['day', 86_400_000], ['hour', 3_600_000], ['minute', 60_000], ['second', 1_000]
];

export function formatRelativeTime(value: string, now: Date = new Date()): string {
  const date = new Date(value);
  if (!Number.isFinite(date.getTime())) return value;
  const difference = date.getTime() - now.getTime();
  const format = new Intl.RelativeTimeFormat('en-US', { numeric: 'auto' });
  for (const [unit, size] of RELATIVE_UNITS) {
    if (Math.abs(difference) >= size) return format.format(Math.round(difference / size), unit);
  }
  return format.format(0, 'second');
}

export function formatDate(value: string): string {
  const date = new Date(value);
  return Number.isNaN(date.valueOf()) ? value : new Intl.DateTimeFormat(undefined, { dateStyle: 'medium' }).format(date);
}

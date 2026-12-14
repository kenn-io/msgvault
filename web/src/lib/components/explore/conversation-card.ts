import type { EntryRow } from '../../explore/models';
import { sourceTypeLabel } from '../../sources/labels';
import { formatShortDate } from '../../util/format';

/** Titles that importers give a chat with no name of its own. */
const GENERIC_TITLES = new Set(['', 'conversation', '(untitled)', 'untitled', 'chat']);

/**
 * Bridges sometimes leave an opaque identifier (such as "+EAA=" or
 * "+CgAQ9Y/e0gY=") where a name should be. A phone number stays.
 */
export function isOpaqueLabel(label: string): boolean {
  const value = label.trim();
  if (value === '' || value === 'Me') return true;
  if (/^\+?[\d\s().-]+$/.test(value)) return false;
  return /^\+[A-Za-z0-9/+]+=*$/.test(value);
}

/** The people of a row worth naming, without the owner's "Me" and opaque identifiers. */
export function namedPeople(row: Pick<EntryRow, 'participant_labels'>): string[] {
  const seen = new Set<string>();
  const names: string[] = [];
  for (const label of row.participant_labels ?? []) {
    const name = label.trim();
    if (isOpaqueLabel(name) || seen.has(name)) continue;
    seen.add(name);
    names.push(name);
  }
  return names;
}

/**
 * The card title: the row's own title, else the person on the other side,
 * else the people named on the row.
 */
export function cardTitle(row: Pick<EntryRow, 'title' | 'participant_labels' | 'source_identifier' | 'counterpart_label'>): string {
  const title = row.title.trim();
  if (!GENERIC_TITLES.has(title.toLowerCase()) && !isOpaqueLabel(title)) return title;
  const counterpart = row.counterpart_label?.trim() ?? '';
  if (!isOpaqueLabel(counterpart)) return counterpart;
  const people = namedPeople(row);
  if (people.length > 0) return people.join(', ');
  return title || row.source_identifier || '(untitled)';
}

/** Group chats and channels name who spoke last and how many are in them. */
export function isGroupConversation(type: string | undefined): boolean {
  return type === 'group_chat' || type === 'channel';
}

const CHANNELS: Record<string, string> = {
  email: 'Mail',
  whatsapp: 'WhatsApp',
  imessage: 'iMessage',
  sms: 'SMS',
  mms: 'SMS',
  signal: 'Signal',
  telegram: 'Telegram',
  slack: 'Slack',
  discord: 'Discord',
  matrix: 'Matrix',
  calendar_event: 'Calendar',
  calendar: 'Calendar',
  meeting: 'Meeting',
};

/** The channel the row came through, in words a reader knows. */
export function channelLabel(row: Pick<EntryRow, 'kind' | 'message_type' | 'source_type'>): string {
  const type = row.message_type.toLowerCase();
  if (CHANNELS[type]) return CHANNELS[type];
  const kind = row.kind.toLowerCase();
  if (kind === 'event') return 'Calendar';
  if (kind === 'meeting') return 'Meeting';
  if (kind === 'email') return 'Mail';
  if (kind === 'file') return 'File';
  return sourceTypeLabel(row.source_type) || 'Message';
}

/** The second line of a card: who wrote last, when a group makes it unclear, then what they said. */
export function cardPreview(row: Pick<EntryRow, 'preview' | 'sender_label' | 'conversation_type' | 'match'>): string {
  const text = (row.match?.strongest_excerpt || row.preview || '').replace(/￼/g, '').replace(/\s+/g, ' ').trim();
  const sender = row.sender_label?.trim();
  return isGroupConversation(row.conversation_type) && sender && !isOpaqueLabel(sender) ? `${sender}: ${text}` : text;
}

/** The third line: channel, then group size or message count. */
export function cardMeta(row: Pick<EntryRow, 'kind' | 'message_type' | 'source_type' | 'conversation_type' | 'message_count' | 'participant_labels'>): string {
  const parts = [channelLabel(row)];
  const members = (row.participant_labels ?? []).filter((label) => label.trim() !== '').length;
  if (isGroupConversation(row.conversation_type) && members > 2) parts.push(`${members} members`);
  if (row.message_count > 1) parts.push(`${row.message_count.toLocaleString()} messages`);
  return parts.join(' · ');
}

/** "14:05" today, "Tue" this week, then the short date ("Nov 3", "Nov 3, 2024"), which a future date also gets. */
export function cardTime(value: string, now: Date = new Date()): string {
  const date = new Date(value);
  if (Number.isNaN(date.valueOf())) return value;
  const startOfToday = new Date(now.getFullYear(), now.getMonth(), now.getDate());
  const startOfTomorrow = new Date(startOfToday);
  startOfTomorrow.setDate(startOfTomorrow.getDate() + 1);
  if (date >= startOfTomorrow) return formatShortDate(value);
  if (date >= startOfToday) return new Intl.DateTimeFormat(undefined, { timeStyle: 'short' }).format(date);
  const sixDaysAgo = new Date(startOfToday);
  sixDaysAgo.setDate(sixDaysAgo.getDate() - 6);
  if (date >= sixDaysAgo) return new Intl.DateTimeFormat(undefined, { weekday: 'short' }).format(date);
  return formatShortDate(value);
}

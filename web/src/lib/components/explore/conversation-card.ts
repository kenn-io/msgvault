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

/** Group chats and channels name who spoke last and how many are in them. */
export function isGroupConversation(type: string | undefined): boolean {
  return type === 'group_chat' || type === 'channel';
}

/**
 * The card title: the row's own title, else for a direct chat the person on
 * the other side, else the people named on the row. An unnamed group is
 * titled by all its named people, since one counterpart can belong to
 * several groups.
 */
export function cardTitle(row: Pick<EntryRow, 'title' | 'participant_labels' | 'source_identifier' | 'counterpart_label'> & { conversation_type?: string }): string {
  const title = row.title.trim();
  if (!GENERIC_TITLES.has(title.toLowerCase()) && !isOpaqueLabel(title)) return title;
  const people = namedPeople(row);
  if (isGroupConversation(row.conversation_type)) {
    if (people.length > 0) return people.join(', ');
  }
  const counterpart = row.counterpart_label?.trim() ?? '';
  if (!isOpaqueLabel(counterpart)) return counterpart;
  // An opaque counterpart means the other side is unknown; the people may be only the owner.
  if (counterpart === '' && people.length > 0) return people.join(', ');
  return title || row.source_identifier || '(untitled)';
}

/** Kinds of message and item that `sourceTypeLabel` does not name. */
const MESSAGE_KINDS: Record<string, string> = {
  email: 'Mail',
  sms: 'SMS',
  mms: 'SMS',
  imessage: 'iMessage',
  calendar_event: 'Calendar',
  calendar: 'Calendar',
  meeting: 'Meeting',
  meeting_transcript: 'Meeting',
};

/** The channel the row came through, in words a reader knows. */
export function channelLabel(row: Pick<EntryRow, 'kind' | 'message_type' | 'source_type'>): string {
  const type = row.message_type.toLowerCase();
  if (MESSAGE_KINDS[type]) return MESSAGE_KINDS[type];
  const kind = row.kind.toLowerCase();
  if (kind === 'event') return 'Calendar';
  if (kind === 'meeting') return 'Meeting';
  if (kind === 'email') return 'Mail';
  if (kind === 'file') return 'File';
  if (type !== '' && type !== 'other') return sourceTypeLabel(type);
  return sourceTypeLabel(row.source_type) || 'Message';
}

/** The second line of a card: who wrote last, when a group makes it unclear, then what they said. */
export function cardPreview(row: Pick<EntryRow, 'preview' | 'sender_label' | 'conversation_type' | 'match'>): string {
  const excerpt = row.match?.strongest_excerpt;
  const text = (excerpt || row.preview || '').replace(/￼/g, '').replace(/\s+/g, ' ').trim();
  const sender = row.sender_label?.trim();
  // The sender wrote the latest message, which a search excerpt may not come from.
  return !excerpt && isGroupConversation(row.conversation_type) && sender && !isOpaqueLabel(sender) ? `${sender}: ${text}` : text;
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

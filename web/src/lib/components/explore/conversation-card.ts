import type { EntryRow } from '../../explore/models';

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
  // An opaque counterpart means the other side is unknown; with several people the owner may be one of them.
  if (counterpart === '' && people.length === 1) return people[0];
  return title || row.source_identifier || '(untitled)';
}

/** The second line of a card: who wrote last, when a group makes it unclear, then what they said. */
export function cardPreview(row: Pick<EntryRow, 'preview' | 'sender_label' | 'conversation_type' | 'match'>): string {
  const excerpt = row.match?.strongest_excerpt;
  const text = (excerpt || row.preview || '').replace(/￼/g, '').replace(/\s+/g, ' ').trim();
  const sender = row.sender_label?.trim();
  // The sender wrote the latest message, which a search excerpt may not come from.
  return !excerpt && isGroupConversation(row.conversation_type) && sender && !isOpaqueLabel(sender) ? `${sender}: ${text}` : text;
}

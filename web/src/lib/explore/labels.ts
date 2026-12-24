import { sourceDisplayName, sourceIcon, sourceTypeLabel } from '../sources/labels';
import { mailboxStateLabel } from './mailbox-state';
import { groupingDimensionLabel, isGroupingDimension } from '../grouping/catalog';
import type {
  ExploreColumn,
  ExploreFilterDimension,
  ExploreGroupDimension,
  ExploreSearchMode,
  ExploreURLState,
  FileMIMEFamily
} from './models';

const SEARCH_MODES: Record<ExploreSearchMode, string> = {
  full_text: 'Full text',
  semantic: 'Semantic',
  hybrid: 'Hybrid'
};

const PRESENTATIONS: Record<ExploreURLState['presentation'], string> = {
  table: 'Table',
  timeline: 'Timeline',
  files: 'Files',
  conversations: 'Conversations'
};

// Canonical column order: the table renders visible columns in this order.
export const EXPLORE_COLUMNS: ReadonlyArray<{ id: ExploreColumn; label: string }> = [
  { id: 'kind', label: 'Kind' },
  { id: 'people', label: 'People / source' },
  { id: 'title', label: 'Subject / title' },
  { id: 'excerpt', label: 'Excerpt' },
  { id: 'time', label: 'Time' },
  { id: 'attachments', label: 'Attachments' },
  { id: 'size', label: 'Size' }
];

// Where the grouping label reads wrongly as a filter chip (plural, or a different word),
// name it here.
const FILTER_DIMENSIONS: Partial<Record<string, string>> = {
  inbox_state: 'Provider Inbox',
  read_state: 'Provider read status',
  account: 'Account',
  participant: 'Person',
  identity: 'Identity',
  domain: 'Domain',
  message_type: 'Message type',
  mailing_list: 'Mailing list',
  after: 'After',
  before: 'Before',
  deletion: 'Deletion',
  conversation_scope: 'Sources or conversations'
};

export const FILE_FAMILY_LABELS: Record<FileMIMEFamily, string> = {
  image: 'Images',
  pdf: 'PDFs',
  audio: 'Audio',
  video: 'Video',
  text: 'Text',
  document: 'Documents',
  archive: 'Archives',
  other: 'Other'
};

const FAMILY_SINGULAR: Record<FileMIMEFamily, string> = {
  image: 'Image',
  pdf: 'PDF',
  audio: 'Audio',
  video: 'Video',
  text: 'Text',
  document: 'Document',
  archive: 'Archive',
  other: 'File'
};

const KNOWN_MIME: Record<string, string> = {
  'application/pdf': 'PDF',
  'application/zip': 'ZIP archive',
  'application/msword': 'Word document',
  'application/vnd.openxmlformats-officedocument.wordprocessingml.document': 'Word document',
  'application/vnd.ms-excel': 'Excel spreadsheet',
  'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet': 'Excel spreadsheet',
  'application/vnd.ms-powerpoint': 'PowerPoint presentation',
  'application/vnd.openxmlformats-officedocument.presentationml.presentation':
    'PowerPoint presentation',
  'text/plain': 'Text',
  'text/html': 'HTML',
  'text/csv': 'CSV',
  'text/tab-separated-values': 'TSV',
  'text/calendar': 'Calendar invite',
  'message/rfc822': 'Email message'
};

// Keys are `${action}:${reason}`, matching the unavailable_actions the preflight endpoint returns.
const REASONS: Record<string, string> = {
  'export:browser_export_requires_single_message': 'Export works for one message at a time.',
  'export:selection_has_no_exportable_raw_message':
    'The selection has no original message to export.',
  'export:raw_message_unavailable': 'The original message isn’t available.',
  'export_files:selection_contains_no_files': 'The selection has no files.',
  'stage_deletion:selection_contains_items_that_cannot_be_deleted_from_source':
    'None of the selected items can be deleted from their source.'
};

export function sentenceCase(code: string): string {
  const words = code.replace(/[_-]+/g, ' ').trim();
  return words ? words[0]!.toUpperCase() + words.slice(1) : '';
}

export function searchModeLabel(mode: ExploreSearchMode): string {
  return SEARCH_MODES[mode];
}

export function presentationLabel(presentation: ExploreURLState['presentation']): string {
  return PRESENTATIONS[presentation];
}

export function filterDimensionLabel(
  dimension: ExploreFilterDimension | ExploreGroupDimension
): string {
  const explicit = FILTER_DIMENSIONS[dimension];
  if (explicit) return explicit;
  if (isGroupingDimension(dimension)) return groupingDimensionLabel(dimension);
  return sentenceCase(dimension);
}

// filterValueLabel shows a filter value as people read it. A conversation
// scope key names a source or a conversation (source:<id>). An account key
// names a confirmed address (identity:<source>:<base64url address>) or a
// source's unattributed mail; other values show as stored.
export function filterValueLabel(dimension: string, value: string): string {
  if (dimension === 'inbox_state' || dimension === 'read_state') return mailboxStateLabel(dimension, value);
  if (dimension === 'conversation_scope') return /^(source|conversation):\d+$/.test(value) ? sentenceCase(value.replace(':', ' ')) : value;
  if (dimension !== 'account') return value;
  if (/^unattributed:\d+$/.test(value)) return 'Unattributed';
  const identity = /^identity:\d+:([A-Za-z0-9_-]+)$/.exec(value);
  if (!identity?.[1]) return value;
  try {
    const base64 = identity[1].replaceAll('-', '+').replaceAll('_', '/');
    const bytes = Uint8Array.from(atob(base64), (char) => char.charCodeAt(0));
    return new TextDecoder('utf-8', { fatal: true }).decode(bytes);
  } catch {
    return value;
  }
}

// One wording for grouping in chips and saved-view summaries ("Grouped by Person, then Year").
export function groupedByLabel(dimensions: readonly string[]): string {
  const names = dimensions.map((dimension) =>
    filterDimensionLabel(dimension as ExploreFilterDimension | ExploreGroupDimension)
  );
  return `Grouped by ${names.join(', then ')}`;
}

export function fallbackExtension(mimeType: string | undefined, filename?: string): string | undefined {
  return extensionForMime(normalizeMime(mimeType), filename);
}

function normalizeMime(mimeType: string | undefined): string {
  return mimeType?.toLowerCase().split(';')[0]?.trim() ?? '';
}

function extensionForMime(mime: string, filename?: string): string | undefined {
  if (mime && mime !== 'application/octet-stream') return undefined;
  return filename?.match(/^[^.].*\.([a-z0-9]+)$/i)?.[1]?.toLowerCase();
}

export function fileTypeLabel(
  mimeType: string | undefined,
  family: string | undefined,
  filename?: string
): string {
  const mime = normalizeMime(mimeType);
  const extension = extensionForMime(mime, filename);
  if (extension) return extension.toUpperCase();
  const known = KNOWN_MIME[mime];
  if (known) return known;
  const [kind, subtype] = mime.split('/');
  if ((kind === 'image' || kind === 'audio' || kind === 'video') && subtype) {
    return `${subtype.replace(/^x-/, '').toUpperCase()} ${kind}`;
  }
  return family && Object.hasOwn(FAMILY_SINGULAR, family)
    ? FAMILY_SINGULAR[family as FileMIMEFamily]
    : 'File';
}

export const MULTI_ACCOUNT_PREFIX = 'multi_account_selection:';

export function preflightReasonLabel(action: string, reason: string): string {
  if (action === 'stage_deletion' && reason.startsWith(MULTI_ACCOUNT_PREFIX)) {
    const accounts = reason.slice(MULTI_ACCOUNT_PREFIX.length).replace(/ \((\w+)\)(?=, |$)/g, (_, type) => ` (${sourceTypeLabel(type)})`);
    return `You can stage mail from only one account at a time. This selection has mail from ${accounts}.`;
  }
  return REASONS[`${action}:${reason}`] ?? `${sentenceCase(reason)}.`;
}

interface EntryKindPresentation {
  icon: string;
  /** Full name, used as the accessible label ("Email item"). */
  label: string;
  /** Short visible name ("Email"). */
  name: string;
}

function kindPresentation(icon: string, label: string): EntryKindPresentation {
  return { icon, label, name: label.replace(' item', '').replace('Archive', 'Item') };
}

// Mirrors identityindex.TextMessageTypes plus its chat/text fallbacks
// (internal/identityindex/schema.go).
export const CHAT_MESSAGE_TYPES = new Set([
  'chat', 'text', 'google_chat', 'whatsapp', 'signal', 'imessage', 'sms', 'mms', 'rcs',
  'google_voice_text', 'teams', 'discord', 'beeper', 'slack', 'inline', 'fbmessenger', 'instagram', 'matrix', 'chatwoot', 'telegram', 'reddit_chat', 'reddit_pm', 'x_dm', 'line', 'tiktok_export', 'linkedin', 'irc',
  'facebook_comments',
  'instagram_comments',
  'instagram_mentions',
  'facebook_messages',
  'instagram_messages'
]);

// The server-assigned kind wins; the message type covers rows and archive messages without one.
export function entryKindPresentation(kind: string, messageType = ''): EntryKindPresentation {
  const normalizedKind = kind.toLowerCase();
  if (normalizedKind === 'email') return kindPresentation('✉', 'Email item');
  if (normalizedKind === 'conversation') return kindPresentation('◌', 'Conversation item');
  if (normalizedKind === 'event') return kindPresentation('□', 'Calendar event');
  if (normalizedKind === 'meeting') return kindPresentation('◫', 'Meeting item');
  if (normalizedKind === 'file') return kindPresentation('▱', 'File item');
  const normalized = messageType.toLowerCase();
  if (normalized === 'email') return kindPresentation('✉', 'Email item');
  if (CHAT_MESSAGE_TYPES.has(normalized)) return kindPresentation('◌', 'Conversation item');
  if (normalized === 'calendar' || normalized === 'calendar_event') {
    return kindPresentation('□', 'Calendar event');
  }
  if (normalized === 'meeting' || normalized === 'meeting_transcript' || normalized === 'meeting_note' || normalized === 'meeting_minutes') {
    return kindPresentation('◫', 'Meeting item');
  }
  return kindPresentation('◇', 'Archive item');
}

export type SourceInventory = ReadonlyMap<string, { type: string; identifier: string; displayName?: string | null }>;

export function groupRowName(dimension: ExploreGroupDimension, key: string, label: string, sources?: SourceInventory) {
  if (dimension === 'month' && /^\d{4}-\d{2}$/.test(key)) {
    const [year, month] = key.split('-').map(Number);
    return { name: new Intl.DateTimeFormat(undefined, { month: 'short', year: 'numeric' }).format(new Date(year!, month! - 1, 1)) };
  }
  if (dimension === 'source') {
    const source = sources?.get(key);
    const base = sourceDisplayName(source?.type, source?.identifier ?? label);
    const collisions = [...(sources ?? [])].filter(([, item]) => sourceDisplayName(item.type, item.identifier) === base);
    const displaySuffix = (item: { type: string; identifier: string; displayName?: string | null }) =>
      item.displayName?.trim() || (item.type === 'chatwoot' ? '' :
      item.type === 'imap' && item.identifier.includes('://') && item.identifier.lastIndexOf('@') > item.identifier.indexOf('://') + 3
        ? item.identifier.slice(item.identifier.lastIndexOf('@') + 1) : item.identifier);
    const suffixValue = source && displaySuffix(source);
    const sameSuffix = collisions.filter(([, item]) => displaySuffix(item) === suffixValue).length > 1;
    const suffix = !suffixValue || suffixValue === base ? key : `${suffixValue}${sameSuffix ? ` · ${key}` : ''}`;
    const name = source && collisions.length > 1 ? `${base} (${suffix})` : base;
    return { name, icon: source?.type ? sourceIcon(source.type) : undefined, title: label };
  }
  if (dimension === 'kind' || dimension === 'message_type') {
    const presentation = dimension === 'kind' ? entryKindPresentation(key) : entryKindPresentation('', key);
    return { name: dimension === 'kind' ? presentation.name : sentenceCase(key), icon: presentation.icon };
  }
  return { name: label };
}

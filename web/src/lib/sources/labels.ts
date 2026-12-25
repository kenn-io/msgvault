import Mail from '@lucide/svelte/icons/mail';
import MessageCircle from '@lucide/svelte/icons/message-circle';
import Mic from '@lucide/svelte/icons/mic';
import Calendar from '@lucide/svelte/icons/calendar';
import Archive from '@lucide/svelte/icons/archive';
import type { SourceStatus } from '../api/generated/models';
import { sentenceCase } from '../explore/labels';

// Curated friendly labels for daemon source types. Other codes use
// sentenceCase, including twenty → Twenty. An empty type shows no label:
// the identifier stands alone.
const SOURCE_TYPES: Readonly<Record<string, string>> = {
  '': '', gmail: 'Gmail', imap: 'IMAP', msmail: 'Microsoft mail', teams: 'Teams',
  discord: 'Discord', github: 'GitHub', parcel: 'Parcel', feed: 'Feeds', chatwoot: 'Chatwoot', meeting_import: 'Meeting import', message_import: 'Message import', synctech_sms: 'SMS backup',
  imazing_csv: 'iMazing CSV', circleback: 'Circleback', plaud: 'Plaud', pocket: 'Pocket', gcal: 'Google Calendar', mscalendar: 'Microsoft calendar', caldav: 'CalDAV calendar', ics: 'ICS import', hex: 'Hex', muesli: 'Muesli',
  granola: 'Granola', notion_meetings: 'Notion meetings', twilio: 'Twilio', bland: 'Bland', pst: 'PST import',
  'apple-mail': 'Apple Mail', mbox: 'Mbox import', beeper: 'Beeper', slack: 'Slack', inline: 'Inline', matrix: 'Matrix',
  eml: 'EML import', maildir: 'Maildir import', whatsapp: 'WhatsApp', signal: 'Signal',
  apple_messages: 'Apple Messages', facebook_messenger: 'Facebook Messenger',
  facebook_comments: 'Facebook Page comments',
  instagram_comments: 'Instagram comments',
  'google-groups': 'Google Groups', google_chat: 'Google Chat',
  tiktok_export: 'TikTok export',
  linkedin_export: 'LinkedIn export',
  instagram_export: 'Instagram export'
};
export function sourceTypeLabel(code: string): string {
  return Object.hasOwn(SOURCE_TYPES, code) ? SOURCE_TYPES[code]! : sentenceCase(code);
}

// API import sources receive data when a client posts it; they have nothing
// to sync or schedule.
const ON_DEMAND_SOURCE_TYPES: ReadonlySet<string> = new Set(['meeting_import', 'message_import']);
/**
 * The parts that tell a source apart from its displayed name, in order: a
 * part that repeats the name, or an earlier part, exactly says nothing new.
 * Case counts, since an identifier is typed as spelled.
 */
export function sourceDetails(name: string, ...parts: (string | undefined)[]): string[] {
  const shown = [name];
  const details: string[] = [];
  for (const part of parts) {
    if (!part || shown.includes(part)) continue;
    shown.push(part);
    details.push(part);
  }
  return details;
}

export function isOnDemandSourceType(code: string): boolean {
  return ON_DEMAND_SOURCE_TYPES.has(code);
}

type StateSource = Pick<SourceStatus, 'active_sync' | 'latest_sync'> & Partial<Pick<SourceStatus, 'scheduler_queued' | 'scheduler_started_at' | 'unresolved' | 'needs_sign_in'>>;

export function syncRunning(source: StateSource): boolean {
  return Boolean(source.active_sync || source.scheduler_started_at || source.latest_sync?.status === 'running');
}

/** The run state a source shows, or undefined when it has never synced. */
export function sourceRunState(source: StateSource): string | undefined {
  const latest = source.latest_sync;
  const partial = (latest?.errors_count ?? 0) > 0 || Boolean(source.unresolved);
  if (syncRunning(source)) return 'running';
  if (source.scheduler_queued && latest?.status !== 'failed' && !(latest?.status === 'completed' && partial)) return 'queued';
  if (!latest) return undefined;
  if (latest.status === 'paused') return 'paused';
  if (latest.status === 'cancelled') return 'cancelled';
  if (source.needs_sign_in) return 'needs_sign_in';
  // A file import that skipped items ends failed, yet the rest of the file imported.
  if (latest.status === 'failed') return latest.errors_count > 0 && source.unresolved ? 'partial' : 'failed';
  if (latest.status === 'completed') return partial ? 'partial' : 'succeeded';
  return undefined;
}

/** The stored reason a source last failed. */
export function sourceFailure(
  source: Pick<SourceStatus, 'latest_sync' | 'scheduler_last_error'>,
): string | undefined {
  const message = source.latest_sync?.error_message || source.scheduler_last_error;
  return message || undefined;
}

export function needsReanchor(source: Pick<SourceStatus, 'sync_unavailable_reason'>): boolean {
  return source.sync_unavailable_reason === 'reanchor_required';
}

/** The sync or recovery command for a source that cannot sync right now. */
export function syncCommand(source: Pick<SourceStatus, 'id' | 'source_type' | 'sync_unavailable_reason' | 'last_successful_sync'> & Partial<Pick<SourceStatus, 'identifier'>>): string | undefined {
  if (needsReanchor(source) && source.source_type === 'beeper' && source.identifier) {
    return `msgvault sync-beeper reanchor --account ${source.identifier}`;
  }
  if (!['sync_not_configured', 'scheduler_unavailable'].includes(source.sync_unavailable_reason ?? '')) return undefined;
  if (!['gmail', 'imap', 'msmail'].includes(source.source_type)) return undefined;
  return `msgvault ${source.source_type !== 'msmail' && !source.last_successful_sync ? 'sync-full' : 'sync'} --source-id ${source.id}`;
}

/** The command to mark an unschedulable Beeper source history-only. */
export function historyOnlyCommand(
  source: Pick<SourceStatus, 'id' | 'source_type' | 'sync_unavailable_reason'>,
): string | undefined {
  if (source.source_type !== 'beeper') return undefined;
  if (!['reanchor_required', 'excluded_by_config', 'not_in_allowlist'].includes(source.sync_unavailable_reason ?? '')) {
    return undefined;
  }
  return `msgvault update-account --source-id ${source.id} --history-only`;
}

/** Source types whose schedule, filters, and attachment rules live in the settings catalog. */
export const SOURCE_SETTING_PREFIX: Readonly<Record<string, string>> = {
  beeper: 'beeper',
  slack: 'slack',
  inline: 'inline',
  discord: 'discord',
  teams: 'teams',
  telegram_sync: 'telegram',
};

export const SOURCE_SETTINGS_WITHOUT_OVERRIDES: ReadonlySet<string> = new Set(['telegram_sync']);


const SYNC_UNAVAILABLE: Readonly<Record<string, string>> = {
  source_not_schedulable: 'Imported file — nothing to sync',
  history_only: 'History only',
  reanchor_required: 'Re-anchor required',
  excluded_by_config: 'Excluded by config',
  not_in_allowlist: 'Not in allowlist',
  sync_already_running: 'Sync in progress',
  scheduler_unavailable: 'Scheduler unavailable',
  sync_not_configured: 'Sync not set up'
};


export function syncUnavailableLabel(code: string | undefined): string {
  return code !== undefined && Object.hasOwn(SYNC_UNAVAILABLE, code) ? SYNC_UNAVAILABLE[code]! : 'Sync unavailable';
}

// The username of an "imaps://user@host" identifier, or the identifier.
export function sourceMailbox(identifier: string): string {
  const scheme = identifier.indexOf('://');
  if (scheme < 0) return identifier.toLowerCase();
  const rest = identifier.slice(scheme + 3);
  const at = rest.lastIndexOf('@');
  if (at <= 0) return identifier.toLowerCase();
  try {
    return decodeURIComponent(rest.slice(0, at)).toLowerCase();
  } catch {
    return rest.slice(0, at).toLowerCase();
  }
}

export function sourceDisplayName(type: string | undefined, identifier: string): string {
  if (type === 'gmail' || type === 'msmail') return identifier;
  if (type === 'imap') return sourceMailbox(identifier);
  return type && Object.hasOwn(SOURCE_TYPES, type) ? sourceTypeLabel(type) : identifier;
}

export function sourceIcon(type: string) {
  if (['gmail', 'imap', 'msmail', 'pst', 'apple-mail', 'mbox', 'eml', 'maildir', 'google-groups'].includes(type)) return Mail;
  if (['teams', 'discord', 'synctech_sms', 'imazing_csv', 'twilio', 'bland', 'beeper', 'slack', 'inline', 'matrix', 'whatsapp', 'signal', 'apple_messages', 'facebook_messenger', 'google_chat', 'instagram_export', 'chatwoot'].includes(type)) return MessageCircle;
  if (['meeting_import', 'circleback', 'plaud', 'pocket', 'hex', 'muesli', 'granola', 'notion_meetings'].includes(type)) return Mic;
  return type === 'gcal' ? Calendar : Archive;
}

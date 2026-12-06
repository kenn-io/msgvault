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
  discord: 'Discord', feed: 'Feeds', chatwoot: 'Chatwoot', meeting_import: 'Meeting import', message_import: 'Message import', synctech_sms: 'SMS backup',
  imazing_csv: 'iMazing CSV', circleback: 'Circleback', plaud: 'Plaud', pocket: 'Pocket', gcal: 'Google Calendar', mscalendar: 'Microsoft calendar', ics: 'ICS import', muesli: 'Muesli',
  granola: 'Granola', notion_meetings: 'Notion meetings', twilio: 'Twilio', bland: 'Bland', pst: 'PST import',
  'apple-mail': 'Apple Mail', mbox: 'Mbox import', beeper: 'Beeper', slack: 'Slack', inline: 'Inline', matrix: 'Matrix',
  eml: 'EML import', maildir: 'Maildir import', whatsapp: 'WhatsApp',
  apple_messages: 'Apple Messages', facebook_messenger: 'Facebook Messenger',
  facebook_comments: 'Facebook Page comments',
  instagram_comments: 'Instagram comments',
  'google-groups': 'Google Groups',
  tiktok_export: 'TikTok export',
  linkedin_export: 'LinkedIn export'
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

type StateSource = Pick<SourceStatus, 'active_sync' | 'latest_sync'> & Partial<Pick<SourceStatus, 'source_type' | 'scheduler_queued' | 'scheduler_started_at' | 'unresolved' | 'unresolved_run_ids'>>;

export const isMailSummary = (type: string): boolean => ['gmail', 'imap', 'msmail', 'mbox', 'eml', 'maildir', 'pst', 'hey', 'google-groups'].includes(type);

export function syncRunning(source: StateSource): boolean {
  return Boolean(source.active_sync || source.scheduler_started_at || source.latest_sync?.status === 'running');
}

/** The run state a source shows, or undefined when it has never synced. */
export function sourceRunState(source: StateSource): string | undefined {
  const latest = source.latest_sync;
  const mailImport = source.unresolved?.groups.some(group => ['import-mbox', 'import-eml', 'import-maildir', 'import-pst'].includes(group.retry));
  const partial = source.source_type && !isMailSummary(source.source_type) && !mailImport ? (latest?.errors_count ?? 0) > 0 : Boolean(latest && (source.unresolved_run_ids?.includes(latest.id) ?? latest.errors_count > 0)) || (source.unresolved?.total ?? 0) > 0;
  if (syncRunning(source)) return 'running';
  if (source.scheduler_queued && latest?.status !== 'failed' && !(latest?.status === 'completed' && partial)) return 'queued';
  if (!latest) return undefined;
  if (latest.status === 'paused') return 'paused';
  if (latest.status === 'cancelled') return 'cancelled';
  if (latest.status === 'failed') return 'failed';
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

/** The sync command for a source that has no schedule. */
export function syncCommand(source: Pick<SourceStatus, 'id' | 'source_type' | 'sync_unavailable_reason' | 'last_successful_sync'>): string | undefined {
  if (source.sync_unavailable_reason !== 'sync_not_configured') return undefined;
  if (!['gmail', 'imap', 'msmail'].includes(source.source_type)) return undefined;
  return `msgvault ${source.source_type !== 'msmail' && !source.last_successful_sync ? 'sync-full' : 'sync'} --source-id ${source.id}`;
}

/** Source types whose schedule, filters, and attachment rules live in the settings catalog. */
export const SOURCE_SETTING_PREFIX: Readonly<Record<string, string>> = {
  beeper: 'beeper',
  slack: 'slack',
  inline: 'inline',
  discord: 'discord',
  teams: 'teams',
};


const SYNC_UNAVAILABLE: Readonly<Record<string, string>> = {
  source_not_schedulable: 'Imported file — nothing to sync',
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
  if (['teams', 'discord', 'synctech_sms', 'imazing_csv', 'twilio', 'bland', 'beeper', 'slack', 'inline', 'matrix', 'whatsapp', 'apple_messages', 'facebook_messenger', 'chatwoot'].includes(type)) return MessageCircle;
  if (['meeting_import', 'circleback', 'plaud', 'pocket', 'muesli', 'granola', 'notion_meetings'].includes(type)) return Mic;
  return type === 'gcal' ? Calendar : Archive;
}

import { sourceDisplayName } from './labels';
import { describe, expect, it } from 'vitest';
import { historyOnlyCommand, syncCommand, sourceDetails, sourceFailure, sourceRunState, sourceTypeLabel, syncUnavailableLabel } from './labels';

const run = (status: string, errors = 0) => ({
  id: 1, source_id: 1, started_at: '2026-07-19T10:00:00Z', completed_at: null, status,
  messages_processed: 1, messages_added: 1, messages_updated: 0, errors_count: errors, error_message: null
});

describe('source labels', () => {
  it.each([
    ['gmail', 'Gmail'], ['imazing_csv', 'iMazing CSV'], ['google_chat', 'Google Chat'],
    ['', ''], ['future_source', 'Future source'], ['constructor', 'Constructor']
  ])('names source type %j', (code, want) => {
    expect(sourceTypeLabel(code)).toBe(want);
  });

  it.each([
    ['source_not_schedulable', 'Imported file — nothing to sync'],
    ['history_only', 'History only'],
    ['reanchor_required', 'Re-anchor required'],
    ['excluded_by_config', 'Excluded by config'],
    ['not_in_allowlist', 'Not in allowlist'],
    ['future_reason', 'Sync unavailable'],
    [undefined, 'Sync unavailable']
  ])('names sync reason %j', (code, want) => expect(syncUnavailableLabel(code)).toBe(want));

  it.each([
    [{ active_sync: null, latest_sync: null, scheduler_queued: true }, 'queued'],
    [{ active_sync: null, latest_sync: run('cancelled'), scheduler_queued: true }, 'queued'],
    [{ active_sync: null, latest_sync: run('failed'), scheduler_queued: true }, 'failed'],
    [{ active_sync: null, latest_sync: run('completed'), scheduler_queued: true }, 'queued'],
    [{ active_sync: null, latest_sync: run('completed'), scheduler_queued: true, scheduler_started_at: '2026-07-19T10:00:00Z' }, 'running'],
    [{ active_sync: null, latest_sync: run('running'), scheduler_queued: true }, 'running'],
    [{ active_sync: null, latest_sync: run('completed', 2), scheduler_queued: true }, 'partial'],
    [{ active_sync: null, latest_sync: run('cancelled') }, 'cancelled'],
    [{ active_sync: null, latest_sync: run('completed', 2) }, 'partial'],
    [{ active_sync: null, latest_sync: run('paused') }, 'paused'],
    [{ active_sync: run('running'), latest_sync: run('completed') }, 'running'],
    [{ active_sync: null, latest_sync: run('completed') }, 'succeeded'],
    [{ active_sync: null, latest_sync: run('completed'), scheduler_queued: true, unresolved: { total: 1, groups: [{ cause: 'download', count: 1, examples: [] }] } }, 'partial'],
    [{ active_sync: null, latest_sync: run('failed') }, 'failed'],
    [{ active_sync: null, latest_sync: run('failed', 2), unresolved: { total: 2, groups: [{ cause: 'download', count: 2, examples: [] }] } }, 'partial'],
    [{ active_sync: null, latest_sync: run('failed'), unresolved: { total: 2, groups: [{ cause: 'download', count: 2, examples: [] }] } }, 'failed'],
    [{ active_sync: null, latest_sync: null }, undefined],
  ])('maps source run state %#', (source, want) => expect(sourceRunState(source)).toBe(want));
});

it('prefers the run error over the scheduler error', () => {
  expect(sourceFailure({ latest_sync: { ...run('paused'), error_message: 'Rate limit reached' }, scheduler_last_error: 'Scheduler stopped' })).toBe('Rate limit reached');
});


it.each([
  ['gmail', 'user@example.com', 'scheduler_unavailable', run('completed'), 'msgvault sync --source-id 4'],
  ['gmail', 'user@example.com', 'scheduler_unavailable', null, 'msgvault sync-full --source-id 4'],
  ['gmail', 'user@example.com', 'sync_not_configured', run('completed'), 'msgvault sync --source-id 4'],
  ['beeper', 'signal', 'sync_not_configured', run('completed'), undefined],
  ['beeper', 'signal', 'reanchor_required', run('completed'), 'msgvault sync-beeper reanchor --account signal'],
  ['gmail', 'user@example.com', 'sync_not_configured', null, 'msgvault sync-full --source-id 4'],
  ['msmail', 'user@example.com', 'sync_not_configured', null, 'msgvault sync --source-id 4'],
] as const)('offers a manual sync command for %s (%s) with reason %s and last successful sync %j', (source_type, identifier, sync_unavailable_reason, last_successful_sync, want) => {
  expect(syncCommand({ id: 4, identifier, source_type, sync_unavailable_reason, last_successful_sync })).toBe(want);
});

it.each([
  ['beeper', 'reanchor_required', 'msgvault update-account --source-id 4 --history-only'],
  ['beeper', 'excluded_by_config', 'msgvault update-account --source-id 4 --history-only'],
  ['beeper', 'not_in_allowlist', 'msgvault update-account --source-id 4 --history-only'],
  ['beeper', 'history_only', undefined],
  ['gmail', 'excluded_by_config', undefined],
] as const)('offers a history-only command for %s with reason %s', (source_type, sync_unavailable_reason, want) => {
  expect(historyOnlyCommand({ id: 4, source_type, sync_unavailable_reason })).toBe(want);
});

describe('sourceDisplayName', () => {
  it.each([
    ['granola', 'fixture-granola', 'Granola'],
    ['gmail', 'person@example.com', 'person@example.com'],
    ['imap', 'imap://person%40example.com@imap.example.com/INBOX', 'person@example.com'],
    [undefined, 'fixture-source', 'fixture-source']
  ])('formats a %s source', (type, identifier, name) => {
    expect(sourceDisplayName(type, identifier!)).toBe(name);
  });
});

it.each([
  ['Feeds', ['Feeds', 'feeds'], ['feeds']],
  ['Feeds', ['Feeds', 'Feeds'], []],
  ['Work', ['Gmail', 'work@example.com'], ['Gmail', 'work@example.com']],
  ['Work', ['Gmail', 'Work'], ['Gmail']],
  ['Releases', ['Message import', 'releases'], ['Message import', 'releases']],
  ['Inbox', ['', undefined], []]
] as const)('shows what tells %s apart from %j', (name, parts, expected) => {
  expect(sourceDetails(name, ...parts)).toEqual(expected);
});

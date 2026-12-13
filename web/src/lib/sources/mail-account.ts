import { addAccount, createImportJob, getImportJob, getMailSignIn, getSourceSyncSettings, runCLI, startMailSignIn } from '../api/generated/api/api';
import type { ImportJobResponse } from '../api/generated/models/importJobResponse';
import type { MailSignInEvent } from '../api/generated/models/mailSignInEvent';
import type { MailSignInRequest } from '../api/generated/models/mailSignInRequest';
import type { MailSignInStatus } from '../api/generated/models/mailSignInStatus';
import type { APIClient } from '../api/client';
import { requireCompletedCLIRun } from '../api/cli-run';

export async function signInStatus(client: APIClient, signal?: AbortSignal): Promise<MailSignInStatus> {
  const result = await getMailSignIn({ ...client, signal });
  if (!result.data) throw new Error(result.error?.message || 'Could not read sign-in settings');
  return result.data;
}

/** Streams one browser sign-in: `onURL` gets each consent page, and aborting `signal` cancels it on the daemon. */
export async function signIn(client: APIClient, body: MailSignInRequest, onURL: (url: string) => void, signal: AbortSignal): Promise<boolean> {
  const { data, error } = await startMailSignIn(body, { ...client, signal });
  if (!data) throw new Error(error?.message || 'Could not start sign-in');
  return (await readSignInEvents(data, onURL)).readonly === true;
}

/** Reads a daemon sign-in stream, passing each consent page to `onURL`, and returns its completion event. */
export async function readSignInEvents(data: ReadableStream<Uint8Array<ArrayBuffer>>, onURL: (url: string) => void): Promise<MailSignInEvent> {
  const reader = data.pipeThrough(new TextDecoderStream()).getReader();
  let buffered = '';
  for (;;) {
    const { done, value } = await reader.read();
    buffered += value ?? '';
    const lines = buffered.split('\n');
    buffered = done ? '' : lines.pop()!;
    for (const line of lines) {
      if (!line.trim()) continue;
      const event = JSON.parse(line) as MailSignInEvent;
      if (event.type === 'url' && event.url) onURL(event.url);
      if (event.type === 'error') throw new Error(event.error || 'Sign-in failed');
      if (event.type === 'complete') return event;
    }
    if (done) throw new Error('Sign-in ended before it finished');
  }
}

/** Runs a registration command and returns the new source's ID from its `--result-json` line. */
export async function registerAccount(client: APIClient, args: string[], password?: string): Promise<{ sourceID: number; identifier: string }> {
  const result = await runCLI({ args: [...args.slice(0, 1), '--result-json', ...args.slice(1)], ...(password ? { env: { MSGVAULT_IMAP_PASSWORD: password } } : {}) }, client);
  if (!result.response.ok) throw new Error(result.error?.message || 'Could not add account');
  for (const line of requireCompletedCLIRun(result.data ?? '').split('\n')) {
    if (!line.startsWith('{')) continue;
    const { source_id: sourceID, identifier } = JSON.parse(line) as { source_id?: unknown; identifier?: unknown };
    if (typeof sourceID === 'number' && Number.isSafeInteger(sourceID) && sourceID > 0 && typeof identifier === 'string' && identifier) return { sourceID, identifier };
  }
  throw new Error('Account registration did not return a source ID');
}

/** Gives a new mail account the daemon's default sync schedule, keeping any schedule it already has and starting one still waiting for a restart. */
export async function scheduleNewAccount(client: APIClient, sourceID: number, identifier: string): Promise<void> {
  const settings = await getSourceSyncSettings({ sourceId: sourceID }, client);
  if (!settings.data) throw new Error(settings.error?.message || 'Could not read the sync schedule');
  const { schedule, enabled, next_sync_at: nextSync } = settings.data;
  if (schedule && (!enabled || nextSync)) return;
  const result = await addAccount({ email: identifier, schedule: '', enabled: true }, client);
  if (!result.data) throw new Error(result.error?.message || 'Could not save the sync schedule');
}

export async function startImport(client: APIClient, account: string, sourceID: number): Promise<ImportJobResponse> {
  const result = await createImportJob({ account, source_id: sourceID }, client);
  if (!result.data) throw new Error(result.error?.message || 'Could not start first sync');
  return result.data;
}

export async function importStatus(client: APIClient, jobId: string, signal?: AbortSignal): Promise<ImportJobResponse> {
  const result = await getImportJob({ jobId }, { ...client, signal });
  if (!result.data) throw new Error(result.error?.message || 'Could not read first sync progress');
  return result.data;
}

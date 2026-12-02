import { createImportJob, getImportJob, getMailSignIn, runCLI } from '../api/generated/api/api';
import type { ImportJobResponse } from '../api/generated/models/importJobResponse';
import type { MailSignInEvent } from '../api/generated/models/mailSignInEvent';
import type { MailSignInRequest } from '../api/generated/models/mailSignInRequest';
import type { MailSignInStatus } from '../api/generated/models/mailSignInStatus';
import type { APIClient } from '../api/client';
import { requireCompletedCLIRun } from '../api/cli-run';

export interface SignInResult { readonly: boolean; email?: string }

export async function signInStatus(client: APIClient, provider: 'gmail' | 'microsoft', email: string, signal?: AbortSignal): Promise<MailSignInStatus> {
  const result = await getMailSignIn({ provider, email }, { ...client, signal });
  if (!result.data) throw new Error(result.error?.message || 'Could not read sign-in settings');
  return result.data;
}

/** Streams one browser sign-in: `onURL` gets each consent page, and aborting `signal` cancels it on the daemon. */
export async function signIn(client: APIClient, body: MailSignInRequest, onURL: (url: string) => void, signal: AbortSignal): Promise<SignInResult> {
  const response = await client.fetch('/api/v1/mail-sign-in', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body), signal });
  if (!response.ok || !response.body) {
    const error = await response.json().catch(() => undefined) as { message?: string } | undefined;
    throw new Error(error?.message || 'Could not start sign-in');
  }
  const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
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
      if (event.type === 'complete') return { readonly: !!event.readonly, ...(event.email ? { email: event.email } : {}) };
    }
    if (done) throw new Error('Sign-in ended before it finished');
  }
}

/** Runs a registration command and returns the new source's ID from its `--result-json` line. */
export async function registerAccount(client: APIClient, args: string[], password?: string): Promise<number> {
  const result = await runCLI({ args: [...args.slice(0, 1), '--result-json', ...args.slice(1)], ...(password ? { env: { MSGVAULT_IMAP_PASSWORD: password } } : {}) }, client);
  if (!result.response.ok) throw new Error(result.error?.message || 'Could not add account');
  for (const line of requireCompletedCLIRun(result.data ?? '').split('\n')) {
    if (!line.startsWith('{')) continue;
    const sourceID = (JSON.parse(line) as { source_id?: unknown }).source_id;
    if (typeof sourceID === 'number' && Number.isSafeInteger(sourceID) && sourceID > 0) return sourceID;
  }
  throw new Error('Account registration did not return a source ID');
}

export async function startImport(client: APIClient, sourceID: number): Promise<ImportJobResponse> {
  const result = await createImportJob({ source_id: sourceID }, client);
  if (!result.data) throw new Error(result.error?.message || 'Could not start first sync');
  return result.data;
}

export async function importStatus(client: APIClient, jobId: string, signal?: AbortSignal): Promise<ImportJobResponse> {
  const result = await getImportJob({ jobId }, { ...client, signal });
  if (!result.data) throw new Error(result.error?.message || 'Could not read first sync progress');
  return result.data;
}

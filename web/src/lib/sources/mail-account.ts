import { addAccount, completeMailSignIn, createImportJob, getImportJob, getMailSignIn, getSourceSyncSettings, reconnectGmailSource, runCLI, startMailSignIn } from '../api/generated/api/api';
import type { ImportJobResponse } from '../api/generated/models/importJobResponse';
import type { MailSignInEvent } from '../api/generated/models/mailSignInEvent';
import type { MailSignInRequest } from '../api/generated/models/mailSignInRequest';
import type { MailSignInStatus } from '../api/generated/models/mailSignInStatus';
import type { APIClient } from '../api/client';
import { requireCompletedCLIRun } from '../api/cli-run';
import { onGoogleReturn } from '../settings/google-return';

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
export async function readSignInEvents(data: ReadableStream<Uint8Array<ArrayBuffer>>, onURL: (url: string, loopback: boolean) => void): Promise<MailSignInEvent> {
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
      if (event.type === 'url' && event.url) onURL(event.url, event.loopback === true);
      if (event.type === 'error') throw new Error(event.error || 'Sign-in failed');
      if (event.type === 'complete') return event;
    }
    if (done) throw new Error('Sign-in ended before it finished');
  }
}

export interface SignInPage {
  url: string;
  /** Google returns to the server computer's own address, which a browser elsewhere can't load. */
  loopback: boolean;
}

/** Signs in again to a Gmail source: `onPage` gets Google's page, and aborting `signal` cancels it on the daemon. */
export async function reconnectGmail(client: APIClient, sourceID: number, onPage: (page: SignInPage) => void, signal: AbortSignal): Promise<void> {
  const { data, error } = await reconnectGmailSource({ source_id: sourceID }, { ...client, signal });
  if (!data) throw new Error(error?.message || 'Could not start sign-in');
  let stop = () => {};
  let fail!: (cause: unknown) => void;
  const lost = new Promise<never>((_, reject) => (fail = reject));
  try {
    await Promise.race([lost, readSignInEvents(data, (url, loopback) => {
      const state = new URL(url).searchParams.get('state') ?? '';
      stop = onGoogleReturn(state, code => { returnGoogleAnswer(client, { state, code }, signal).catch(fail); });
      onPage({ url, loopback });
    })]);
  } finally {
    stop();
  }
}

/** Google's answer from the address it returned to, or undefined when the address has none. */
export function googleAnswer(address: string): { state: string; code: string } | undefined {
  const params = new URLSearchParams(address.trim().replace(/^[^?]*/, '').replace(/#.*$/, ''));
  const state = params.get('state');
  const code = params.get('code') ?? '';
  return state && (code || params.has('error')) ? { state, code } : undefined;
}

export async function returnGoogleAnswer(client: APIClient, answer: { state: string; code: string }, signal: AbortSignal): Promise<void> {
  const result = await completeMailSignIn(answer, { ...client, signal });
  if (!result.data) throw new Error(result.error?.message || 'Could not finish sign-in');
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

/** Gives a new mail account the daemon's default sync schedule, keeping any schedule it already has. */
export async function scheduleNewAccount(client: APIClient, sourceID: number, identifier: string): Promise<void> {
  const settings = await getSourceSyncSettings({ sourceId: sourceID }, client);
  if (!settings.data) throw new Error(settings.error?.message || 'Could not read the sync schedule');
  if (settings.data.schedule) return;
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

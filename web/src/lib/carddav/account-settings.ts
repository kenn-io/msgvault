import { beginMicrosoftCardDAVAuthorization, cancelMicrosoftCardDAVAuthorization, getMicrosoftCardDAVAuthorization } from '../api/generated/api/api';
import type { APIClient } from '../api/client';
import type { CardDAVStatusResponse } from '../api/generated/models';

export interface CardDAVAccountValues {
  provider: string;
  oauthApp: string;
  baseURL: string;
  username: string;
  passwordConfigured: boolean;
  enabled: boolean;
  schedule: string;
}

export const cardDAVRepairCopy: Record<NonNullable<CardDAVStatusResponse['repair_reason']>, string> = {
  account_missing: 'CardDAV account discovery is missing. Test and save the account again.',
  credential_missing: 'No CardDAV credential is stored. Connect the account in CardDAV settings and save it.',
  credential_mismatch: 'The stored credential belongs to different CardDAV account settings. Connect the account again and save.',
  credential_unavailable: 'The stored credential cannot be read right now. Check that its credential store is available, then try again. For password-based accounts, reconnect the provider account or save its password again in CardDAV settings.',
  google_authorization_required: 'Check the selected OAuth app\'s client settings. Connect Google in CardDAV account settings, or run msgvault carddav authorize-google with your account email and OAuth app, then try again.',
  microsoft_authorization_required: 'Connect Microsoft again, then test the connection.',
  runtime_unavailable:
    'CardDAV is configured but unavailable in this daemon session. Test and save the account again, or restart the daemon.',
};

export async function authorizeMicrosoftContacts(client: APIClient, email: string, signal: AbortSignal, showCode: (uri: string, code: string) => void): Promise<void> {
  const start = await beginMicrosoftCardDAVAuthorization({ email }, { ...client, signal });
  if (!start.data) throw new Error(typeof start.error?.message === 'string' ? start.error.message : 'Unable to start Microsoft sign-in.');
  const { state, verification_uri, user_code, expires_at } = start.data;
  try {
    showCode(verification_uri, user_code);
    while (!signal.aborted) {
      const finalCheck = Date.now() >= Date.parse(expires_at);
      if (!finalCheck) await new Promise<void>((resolve, reject) => {
        const timer = setTimeout(() => { signal.removeEventListener('abort', abort); resolve(); }, 2000);
        const abort = () => { clearTimeout(timer); reject(new Error('Microsoft sign-in cancelled.')); };
        signal.addEventListener('abort', abort, { once: true });
        if (signal.aborted) abort();
      });
      const result = await getMicrosoftCardDAVAuthorization({ state }, { ...client, signal });
      if (!result.data) throw new Error('Microsoft sign-in expired. Connect again.');
      if (result.data.status === 'authorized') return;
      if (result.data.status === 'failed') throw new Error(result.data.message || 'Microsoft sign-in failed.');
      if (finalCheck) break;
    }
    throw new Error(signal.aborted ? 'Microsoft sign-in cancelled.' : 'Microsoft sign-in expired. Connect again.');
  } finally {
    const cleanup = new AbortController();
    const timer = setTimeout(() => cleanup.abort(), 2000);
    try {
      await cancelMicrosoftCardDAVAuthorization({ state }, { ...client, signal: cleanup.signal });
    } catch {
      // Cleanup must not replace the sign-in result.
    } finally {
      clearTimeout(timer);
    }
  }
}

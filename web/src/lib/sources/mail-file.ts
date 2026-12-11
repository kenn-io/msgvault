import { isMacPlatform } from '@kenn-io/kit-ui';
import { listMailFiles as listMailFilesRequest, runCLI } from '../api/generated/api/api';
import type { MailFile } from '../api/generated/models/mailFile';
import type { APIClient } from '../api/client';
import { readCompletedCLIRun } from '../api/cli-run';

export async function listMailFiles(client: APIClient): Promise<MailFile[]> {
  const result = await listMailFilesRequest(client);
  if (!result.data) throw new Error(result.error?.message || 'Could not read Downloads');
  return result.data.files ?? [];
}

/** Removes one pair of double quotes, as pasted by Explorer's "Copy as path". Display and importer choice only; the daemon gets the path as typed. */
export function unquoteMailPath(path: string): string {
  return path.length >= 2 && path.startsWith('"') && path.endsWith('"') ? path.slice(1, -1) : path;
}

/** An example path in the browser's operating system's style. */
export function mailFileExamplePath(): string {
  if (typeof navigator !== 'undefined' && /Win/.test(navigator.platform ?? navigator.userAgent ?? '')) return 'C:\\Users\\you\\Downloads\\All mail.mbox';
  return isMacPlatform() ? '/Users/you/Downloads/All mail.mbox' : '/home/you/Downloads/All mail.mbox';
}

/** A plain sentence when the CLI's first error line says the selected file doesn't exist, else undefined. */
export function mailFileNotFound(message: string): string | undefined {
  const quoted = /^file not found: ("(?:[^"\\]|\\.)*")$/.exec(message.split('\n')[0].replace(/\r$/, ''))?.[1];
  if (quoted === undefined) return undefined;
  try {
    return `Can't find ${JSON.parse(quoted) as string} at that location. Check the path, or use Look in Downloads.`;
  } catch {
    return undefined;
  }
}

/** Aborting the signal stops the import; a rerun resumes it. */
export async function importMailFile(client: APIClient, path: string, email: string, signal: AbortSignal): Promise<{ stdout: string; stderr: string }> {
  const command = /\.pst$/i.test(unquoteMailPath(path)) ? 'import-pst' : 'import-mbox';
  const result = await runCLI({ args: [command, '--', email, path] }, { ...client, signal });
  if (!result.response.ok) throw new Error(result.error?.message || 'Could not import the file');
  return readCompletedCLIRun(result.data ?? '');
}

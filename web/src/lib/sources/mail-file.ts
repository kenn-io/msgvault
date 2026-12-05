import { listMailFiles as listMailFilesRequest, runCLI } from '../api/generated/api/api';
import type { MailFile } from '../api/generated/models/mailFile';
import type { APIClient } from '../api/client';
import { readCompletedCLIRun } from '../api/cli-run';

export async function listMailFiles(client: APIClient): Promise<MailFile[]> {
  const result = await listMailFilesRequest(client);
  if (!result.data) throw new Error(result.error?.message || 'Could not read Downloads');
  return result.data.files ?? [];
}

/** Aborting the signal stops the import; a rerun resumes it. */
export async function importMailFile(client: APIClient, path: string, email: string, signal: AbortSignal): Promise<{ stdout: string; stderr: string }> {
  const command = /\.pst$/i.test(path) ? 'import-pst' : 'import-mbox';
  const result = await runCLI({ args: [command, '--', email, path] }, { ...client, signal });
  if (!result.response.ok) throw new Error(result.error?.message || 'Could not import the file');
  return readCompletedCLIRun(result.data ?? '');
}

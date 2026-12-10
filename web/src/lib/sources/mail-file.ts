import { listMailFiles as listMailFilesRequest, runCLI } from '../api/generated/api/api';
import type { MailFile } from '../api/generated/models/mailFile';
import type { APIClient } from '../api/client';
import { readCompletedCLIRun } from '../api/cli-run';
import { messageCount } from '../util/format';

export async function listMailFiles(client: APIClient): Promise<MailFile[]> {
  const result = await listMailFilesRequest(client);
  if (!result.data) throw new Error(result.error?.message || 'Could not read Downloads');
  return result.data.files ?? [];
}

/** Removes one pair of double quotes, as pasted by Explorer's "Copy as path". Display and importer choice only; the daemon gets the path as typed. */
export function unquoteMailPath(path: string): string {
  return path.length >= 2 && path.startsWith('"') && path.endsWith('"') ? path.slice(1, -1) : path;
}

const resultLine = /^Result: added=(\d+) with_errors=(true|false) file=(\S*)$/m;

/**
 * One sentence from the `Result:` line `import-mbox` and `import-pst` print right after their header (printImportResult in
 * cmd/msgvault/cmd/import_mbox.go), or undefined when there is none. Only the first match counts, since text from the
 * imported file prints later. The importer percent-encodes the file's base name; one that isn't UTF-8 shows encoded.
 */
export function importSummary(stdout: string): string | undefined {
  const result = stdout.match(resultLine);
  if (!result) return undefined;
  const added = Number(result[1]);
  let file = result[3];
  try { file = decodeURIComponent(file); } catch { /* not UTF-8: keep the encoded name */ }
  const sentence = added ? `Added ${messageCount(added).replace(/ (messages?)$/, ' new $1')} from “${file}”.` : `No new messages in “${file}”.`;
  return result[2] === 'true' ? `${sentence} The importer reported errors. See Details.` : sentence;
}

/** The importer's output without the `Result:` line importSummary reads, which people only need as the sentence. */
export function importLog(stdout: string): string {
  return stdout.replace(new RegExp(`${resultLine.source}\\n?`, 'm'), '');
}

/** Aborting the signal stops the import; a rerun resumes it. */
export async function importMailFile(client: APIClient, path: string, email: string, signal: AbortSignal): Promise<{ stdout: string; stderr: string }> {
  const command = /\.pst$/i.test(unquoteMailPath(path)) ? 'import-pst' : 'import-mbox';
  const result = await runCLI({ args: [command, '--', email, path] }, { ...client, signal });
  if (!result.response.ok) throw new Error(result.error?.message || 'Could not import the file');
  return readCompletedCLIRun(result.data ?? '');
}

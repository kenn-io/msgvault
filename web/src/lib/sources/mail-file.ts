import { listMailFiles as listMailFilesRequest, runCLI, cancelCLIRun } from '../api/generated/api/api';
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

/** An example path in the browser's operating system's style. */
export function mailFileExamplePath(): string {
  const platform = navigator.platform || navigator.userAgent;
  if (/Win/.test(platform)) return 'C:\\Users\\you\\Downloads\\All mail.mbox';
  return /Mac|iPhone|iPad|iPod/.test(platform) ? '/Users/you/Downloads/All mail.mbox' : '/home/you/Downloads/All mail.mbox';
}

/** A plain sentence when the CLI's error says the selected file doesn't exist, else undefined. */
export function mailFileNotFound(message: string): string | undefined {
  const quoted = /^file not found: ("(?:[^"\\\n]|\\.)*")/.exec(message)?.[1];
  if (quoted === undefined) return undefined;
  return `Can't find ${JSON.parse(quoted) as string} at that location. Check the path, or use Look in Downloads.`;
}

const RESULT_LINE = /^Result: added=(\d+) with_errors=(true|false) file=(\S*)$/m;

/** Whether that same first `Result:` line says the importer reported errors. */
export function importReportedErrors(stdout: string): boolean {
  return RESULT_LINE.exec(stdout)?.[2] === 'true';
}

/**
 * One sentence from the `Result:` line `import-mbox` and `import-pst` print right after their header (printImportResult in
 * cmd/msgvault/cmd/import_mbox.go), or undefined when there is none. Only the first match counts, since text from the
 * imported file prints later. The importer percent-encodes the file's base name; one that isn't UTF-8 shows encoded.
 */
export function importSummary(stdout: string): string | undefined {
  const result = stdout.match(RESULT_LINE);
  if (!result) return undefined;
  const added = Number(result[1]);
  let file = result[3];
  try { file = decodeURIComponent(file); } catch { /* not UTF-8: keep the encoded name */ }
  const sentence = added ? `Added ${messageCount(added).replace(/ (messages?)$/, ' new $1')} from “${file}”.` : `No new messages in “${file}”.`;
  return result[2] === 'true' ? `${sentence} The importer reported errors. See Details.` : sentence;
}

export async function cancelMailFileImport(client: APIClient, runId: string): Promise<boolean> {
  const result = await cancelCLIRun({ id: runId }, client);
  if (result.response.status === 404) return false;
  if (!result.response.ok) throw new Error(result.error?.message || 'Could not stop the import');
  return true;
}

/** Importing the same file again resumes from the checkpoint. */
export async function importMailFile(client: APIClient, path: string, email: string, runId: string): Promise<{ stdout: string; stderr: string }> {
  const command = /\.pst$/i.test(unquoteMailPath(path)) ? 'import-pst' : 'import-mbox';
  const result = await runCLI({ args: [command, '--', email, path], run_id: runId }, client);
  if (!result.response.ok) throw new Error(result.error?.message || 'Could not import the file');
  return readCompletedCLIRun(result.data ?? '');
}

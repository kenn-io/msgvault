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

/** The file's name without its folders, for sentences about the import. A backslash splits only a Windows path (`C:\…`, `\\server\…`); on Unix it can be part of a name. */
export function mailFileName(path: string): string {
  const unquoted = unquoteMailPath(path.trim());
  return unquoted.split(/^(?:[A-Za-z]:[\\/]|\\\\)/.test(unquoted) ? /[\\/]/ : '/').pop()!;
}

/**
 * One sentence from the summary `import-mbox` and `import-pst` print (cmd/msgvault/cmd/import_mbox.go, import_pst.go), or
 * undefined when it has no `Added:` line. Both print file names on one line before the counters, so the first `Added:` and
 * `Errors:` lines are the counters. A resumed run counts only what it added since it stopped.
 */
export function importSummary(stdout: string, stderr: string, path: string, resumed = false): string | undefined {
  const added = stdout.match(/^ {2}Added:\s+(\d+)/m);
  if (!added) return undefined;
  const count = Number(added[1]);
  const file = `“${mailFileName(path)}”`;
  const more = `${count.toLocaleString()} more ${count === 1 ? 'message' : 'messages'} added this time.`;
  const sentence = resumed ? `Finished importing ${file}.${count ? ` ${more}` : ''}` :
    count === 0 ? `No new messages in ${file}.` : `Added ${count.toLocaleString()} new ${count === 1 ? 'message' : 'messages'} from ${file}.`;
  const errors = Number(stdout.match(/^ {2}Errors:\s+(\d+)/m)?.[1] ?? 0) > 0 || /^Import complete \(with errors\)\./m.test(stdout);
  return errors ? `${sentence} The importer reported errors. See Details.` : stderr.trim() ? `${sentence} See Details.` : sentence;
}

/** Aborting the signal stops the import; a rerun resumes it. */
export async function importMailFile(client: APIClient, path: string, email: string, signal: AbortSignal): Promise<{ stdout: string; stderr: string }> {
  const command = /\.pst$/i.test(unquoteMailPath(path)) ? 'import-pst' : 'import-mbox';
  const result = await runCLI({ args: [command, '--', email, path] }, { ...client, signal });
  if (!result.response.ok) throw new Error(result.error?.message || 'Could not import the file');
  return readCompletedCLIRun(result.data ?? '');
}

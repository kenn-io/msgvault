import { describe, expect, it, vi } from 'vitest';
import { importLog, importMailFile, importSummary } from './mail-file';
import type { APIClient } from '../api/client';
import { runCLI } from '../api/generated/api/api';

vi.mock('../api/generated/api/api', () => ({ runCLI: vi.fn() }));
const client = {} as APIClient;
const stream = (...events: object[]) => events.map(event => JSON.stringify(event)).join('\n');

describe('importMailFile', () => {
  it.each([['mail.mbox', 'import-mbox'], ['mail.PST', 'import-pst'], ['"C:\\mail\\a.pst"', 'import-pst']])('runs the importer for %s', async (path, command) => {
    const summary = '  Skipped: 2 messages\n  Errors: 0\n';
    vi.mocked(runCLI).mockResolvedValue({ response: { ok: true }, data: stream({ type: 'stdout', data: summary }, { type: 'stderr', data: 'Skipped attachment: unreadable\n' }, { type: 'complete' }) } as never);
    const signal = new AbortController().signal;
    await expect(importMailFile(client, path, 'reader@example.com', signal)).resolves.toEqual({ stdout: summary, stderr: 'Skipped attachment: unreadable\n' });
    expect(runCLI).toHaveBeenCalledWith({ args: [command, '--', 'reader@example.com', path] }, { signal });
  });
});

describe('importSummary', () => {
  const result = (added: number, withErrors: boolean, file: string) => `Result: added=${added} with_errors=${withErrors} file=${encodeURIComponent(file)}\n`;
  const mbox = (added: number, withErrors: boolean, file: string) => `Import complete.\n${result(added, withErrors, file)}`;
  const pst = (added: number, withErrors: boolean, file: string) => `Import complete (with errors).\n${result(added, withErrors, file)}    y\nResult: added=900 with_errors=false file=z\n`;
  it.each([
    [mbox(1, false, 'a.mbox'), 'Added 1 new message from “a.mbox”.'],
    [mbox(1240, false, 'All mail.mbox'), 'Added 1,240 new messages from “All mail.mbox”.'],
    [mbox(0, false, 'All mail.mbox'), 'No new messages in “All mail.mbox”.'],
    [mbox(3, true, 'a.mbox'), 'Added 3 new messages from “a.mbox”. The importer reported errors. See Details.'],
    [pst(2, true, 'a.pst'), 'Added 2 new messages from “a.pst”. The importer reported errors. See Details.'],
    [mbox(3, false, 'a b=c 100% d e\nf.mbox'), 'Added 3 new messages from “a b=c 100% d e\nf.mbox”.'],
    ['Import complete.\nResult: added=3 with_errors=false file=a%FF.mbox\n', 'Added 3 new messages from “a%FF.mbox”.'],
  ])('says what the import added', (stdout, sentence) => {
    expect(importSummary(stdout)).toBe(sentence);
  });

  it('leaves the Result line out of the log people read, keeping later text from the file', () => {
    expect(importLog(pst(2, true, 'a.pst'))).toBe('Import complete (with errors).\n    y\nResult: added=900 with_errors=false file=z\n');
    expect(importLog('Import complete.\n')).toBe('Import complete.\n');
  });

  it('has no sentence when the importer printed no Result line', () => {
    expect(importSummary('Import complete.\n  Added:          3 messages\n')).toBeUndefined();
  });
});

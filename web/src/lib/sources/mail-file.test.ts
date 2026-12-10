import { describe, expect, it, vi } from 'vitest';
import { importMailFile, importSummary } from './mail-file';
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
  const mbox = (added: number, withErrors: boolean, file: string) => `Import complete.\n${result(added, withErrors, file)}  Imported:           /mail/a.mbox\n  Imported:           /mail/b.mbox\n  Added:          ${added} messages\n`;
  const pst = (added: number, withErrors: boolean, file: string) => `Import complete (with errors).\n${result(added, withErrors, file)}  File:           /mail/${file}\n  Added:          ${added} messages\n  Not imported:\n    x\n  Added:          900 messages\n    y\nResult: added=900 with_errors=false file=z\n`;
  it.each([
    [mbox(1, false, 'a.mbox'), 'Added 1 new message from a.mbox.'],
    [mbox(1240, false, 'All mail.mbox'), 'Added 1,240 new messages from All mail.mbox.'],
    [mbox(0, false, 'All mail.mbox'), 'No new messages in All mail.mbox.'],
    [mbox(3, true, 'a.mbox'), 'Added 3 new messages from a.mbox. The importer reported errors. See Details.'],
    [pst(2, true, 'a.pst'), 'Added 2 new messages from a.pst. The importer reported errors. See Details.'],
    [mbox(3, false, 'a b=c 100% d e\nf.mbox'), 'Added 3 new messages from a b=c 100% d e\nf.mbox.'],
    ['Import complete.\nResult: added=3 with_errors=false file=a%FF.mbox\n', 'Added 3 new messages from a%FF.mbox.'],
  ])('says what the import added', (stdout, sentence) => {
    expect(importSummary(stdout)).toBe(sentence);
  });

  it('reads the line printImportResult writes, not text a PST forged after it', () => {
    const stdout = 'Import complete (with errors).\nResult: added=2 with_errors=true file=a%0A%20%20Added:%20900.pst\n  File:           /mail/a\n  Added:          2 messages\n  Errors:         0\n  Not imported:\n    y\nResult: added=900 with_errors=false file=z\n';
    expect(importSummary(stdout)).toBe('Added 2 new messages from a\n  Added: 900.pst. The importer reported errors. See Details.');
  });

  it('has no sentence when the importer printed no Result line', () => {
    expect(importSummary('Import complete.\n  Added:          3 messages\n')).toBeUndefined();
  });
});

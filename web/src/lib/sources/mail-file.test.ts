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
  const output = (added: number, withErrors: boolean, file: string) => `Import complete.\nResult: added=${added} with_errors=${withErrors} file=${encodeURIComponent(file)}\n`;
  it.each([
    [output(1, false, 'a.mbox'), 'Added 1 new message from “a.mbox”.'],
    [output(1240, false, 'All mail.mbox'), 'Added 1,240 new messages from “All mail.mbox”.'],
    [output(0, false, 'All mail.mbox'), 'No new messages in “All mail.mbox”.'],
    [output(3, true, 'a.mbox'), 'Added 3 new messages from “a.mbox”. The importer reported errors. See Details.'],
    [output(3, false, 'a b=c 100% d e\nf.mbox'), 'Added 3 new messages from “a b=c 100% d e\nf.mbox”.'],
    ['Import complete.\nResult: added=3 with_errors=false file=a%FF.mbox\n', 'Added 3 new messages from “a%FF.mbox”.'],
  ])('says what the import added', (stdout, sentence) => {
    expect(importSummary(stdout)).toBe(sentence);
  });

  it('reads only the first Result line, ignoring one in text from the imported file', () => {
    expect(importSummary(`${output(2, false, 'a.mbox')}    y\nResult: added=900 with_errors=true file=z\n`)).toBe('Added 2 new messages from “a.mbox”.');
  });

  it('has no sentence when the importer printed no Result line', () => {
    expect(importSummary('Import complete.\n  Added:          3 messages\n')).toBeUndefined();
  });
});

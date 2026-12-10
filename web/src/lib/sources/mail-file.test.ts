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
  const summary = (header: string, added: number, errors: number, extra = '') => `${header}\n  Processed:      ${added} messages\n  Added:          ${added} messages\n  Errors:         ${errors}\n${extra}`;
  it.each([
    [summary('Import complete.', 1240, 0), '', '/mail/All mail.mbox', false, 'Added 1,240 new messages from “All mail.mbox”.'],
    [summary('Import complete.', 1, 0), '', '/mail/a.mbox', false, 'Added 1 new message from “a.mbox”.'],
    [summary('Import complete.', 0, 0), '', '/mail/a.mbox', false, 'No new messages in “a.mbox”.'],
    [summary('Import complete (with errors).', 3, 2), '', '/mail/a.mbox', false, 'Added 3 new messages from “a.mbox”. The importer reported errors. See Details.'],
    [summary('Import complete (with errors).', 3, 0, '  Not imported:   1 items\n'), '', '/mail/a.pst', false, 'Added 3 new messages from “a.pst”. The importer reported errors. See Details.'],
    [summary('Import complete.', 3, 1), '', '/mail/a.pst', false, 'Added 3 new messages from “a.pst”. The importer reported errors. See Details.'],
    [summary('Import complete.', 3, 0), 'Skipped message 7: larger than 128 MiB\n', '/mail/a.mbox', false, 'Added 3 new messages from “a.mbox”. See Details.'],
    [summary('Import complete.', 500, 0), '', '/mail/a.mbox', true, 'Finished importing “a.mbox”. 500 more messages added this time.'],
    [summary('Import complete.', 0, 0), '', '/mail/a.mbox', true, 'Finished importing “a.mbox”.'],
    [summary('Import complete.', 3, 0), '', '"C:\\Users\\me\\export.pst"', false, 'Added 3 new messages from “export.pst”.'],
    [summary('Import complete.', 3, 0), '', '\\\\server\\mail\\export.pst', false, 'Added 3 new messages from “export.pst”.'],
    [summary('Import complete.', 3, 0), '', '/mail/2026\\tax.mbox', false, 'Added 3 new messages from “2026\\tax.mbox”.'],
  ])('says what the import added', (stdout, stderr, path, resumed, sentence) => {
    expect(importSummary(stdout, stderr, path, resumed)).toBe(sentence);
  });

  it('reads the counter, not a file name printed before it', () => {
    const stdout = 'Import complete.\n  File:           /mail/a  Added: 900.pst\n  Added:          2 messages\n  Errors:         0\n';
    expect(importSummary(stdout, '', '/mail/a.pst')).toBe('Added 2 new messages from “a.pst”.');
  });

  it('has no sentence when the importer printed no Added line', () => {
    expect(importSummary('Nothing to do.\n', '', '/mail/a.mbox')).toBeUndefined();
  });
});

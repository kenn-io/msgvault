import { describe, expect, it, vi } from 'vitest';
import { importMailFile } from './mail-file';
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

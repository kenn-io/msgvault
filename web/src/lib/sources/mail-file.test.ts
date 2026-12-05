import { describe, expect, it, vi } from 'vitest';
import { importMailFile } from './mail-file';
import { CLIRunError } from '../api/cli-run';
import type { APIClient } from '../api/client';
import { runCLI } from '../api/generated/api/api';

vi.mock('../api/generated/api/api', () => ({ runCLI: vi.fn() }));
const client = {} as APIClient;
const stream = (...events: object[]) => events.map(event => JSON.stringify(event)).join('\n');

describe('importMailFile', () => {
  it.each([['mail.mbox', 'import-mbox'], ['mail.PST', 'import-pst']])('runs the importer for %s', async (path, command) => {
    const summary = '  Skipped: 2 messages\n  Errors: 0\n';
    vi.mocked(runCLI).mockResolvedValue({ response: { ok: true }, data: stream({ type: 'stdout', data: summary }, { type: 'complete' }) } as never);
    const signal = new AbortController().signal;
    await expect(importMailFile(client, path, 'reader@example.com', signal)).resolves.toBe(summary);
    expect(runCLI).toHaveBeenCalledWith({ args: [command, '--', 'reader@example.com', path] }, { signal });
  });
  it('preserves stdout and the error when the command fails', async () => {
    vi.mocked(runCLI).mockResolvedValue({ response: { ok: true }, data: stream({ type: 'stdout', data: 'Errors: 2\n' }, { type: 'complete', error: 'exit status 1' }) } as never);
    await expect(importMailFile(client, 'mail.pst', 'reader@example.com', new AbortController().signal)).rejects.toMatchObject({ message: 'exit status 1', stdout: 'Errors: 2\n' } satisfies Partial<CLIRunError>);
  });
});

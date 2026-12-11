import { afterEach, describe, expect, it, vi } from 'vitest';
import { importMailFile, mailFileExamplePath, mailFileNotFound } from './mail-file';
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

describe('mailFileNotFound', () => {
  it.each([
    ['file not found: "All mail.mbox"', 'All mail.mbox'],
    ['file not found: "All mail.mbox": export file: stat /home/you/Downlods/All mail.mbox: no such file or directory', 'All mail.mbox'],
    ['file not found: "a\\nb.mbox"', 'a\nb.mbox'],
  ])('names the file for %j', (message, name) => {
    expect(mailFileNotFound(message)).toBe(`Can't find ${name} at that location. Check the path, or use Look in Downloads.`);
  });

  it.each([
    'create extracted file: open /imports/x: no such file or directory',
    'export file "/x" is not a regular file',
    'file not found: All mail.mbox',
    'file not found: "a\\q.mbox"',
    'Import failed.',
  ])('ignores %j', message => {
    expect(mailFileNotFound(message)).toBeUndefined();
  });
});

describe('mailFileExamplePath', () => {
  afterEach(() => vi.unstubAllGlobals());

  it.each([
    ['Win32', 'C:\\Users\\you\\Downloads\\All mail.mbox'],
    ['MacIntel', '/Users/you/Downloads/All mail.mbox'],
    ['Linux x86_64', '/home/you/Downloads/All mail.mbox'],
  ])('matches %s', (platform, path) => {
    vi.stubGlobal('navigator', { platform, userAgent: '' });
    expect(mailFileExamplePath()).toBe(path);
  });

  it.each([
    [{ platform: '', userAgent: 'Mozilla/5.0 (Windows NT 10.0; Win64; x64)' }, 'C:\\Users\\you\\Downloads\\All mail.mbox'],
    [{ platform: '', userAgent: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0)' }, '/Users/you/Downloads/All mail.mbox'],
    [{ userAgent: 'Mozilla/5.0 (Windows NT 10.0; Win64; x64)' }, 'C:\\Users\\you\\Downloads\\All mail.mbox'],
  ])('uses the userAgent when platform is %o', (nav, path) => {
    vi.stubGlobal('navigator', nav);
    expect(mailFileExamplePath()).toBe(path);
  });
});

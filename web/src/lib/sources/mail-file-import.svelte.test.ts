import { afterEach, describe, expect, it, vi } from 'vitest';
import type { APIClient } from '../api/client';
import { CLIRunError, CLIRunLost } from '../api/cli-run';
import { mailFileImport } from './mail-file-import.svelte';
import { cancelMailFileImport, importMailFile } from './mail-file';

vi.mock('./mail-file', async importOriginal => ({
  ...await importOriginal<typeof import('./mail-file')>(),
  importMailFile: vi.fn(),
  cancelMailFileImport: vi.fn(),
}));

const client = {} as APIClient;

afterEach(() => {
  mailFileImport.dismiss();
  vi.useRealTimers();
  vi.resetAllMocks();
  vi.unstubAllGlobals();
});

function pendingImport() {
  let reject!: (error: Error) => void;
  vi.mocked(importMailFile).mockReturnValue(new Promise((_resolve, rejectPromise) => { reject = rejectPromise; }));
  return (error: Error) => reject(error);
}

describe('mail file cancellation', () => {
  it('keeps stopping after a lost stream until the stop is accepted', async () => {
    vi.useFakeTimers();
    const reject = pendingImport();
    vi.mocked(cancelMailFileImport).mockResolvedValueOnce(false).mockResolvedValueOnce(true);
    const started = mailFileImport.start(client);
    const stopping = mailFileImport.cancel(client);
    await vi.advanceTimersByTimeAsync(0);
    reject(new CLIRunLost('Lost contact'));
    await started;
    expect(mailFileImport.state).toBe('stopping');
    expect(mailFileImport.lost).toBe(true);
    await vi.advanceTimersToNextTimerAsync();
    await stopping;
    expect(mailFileImport.state).toBe('unconfirmed');
  });

  it('keeps Stop available after a lost stream and a 404, then reports an unconfirmed stop', async () => {
    const reject = pendingImport();
    vi.mocked(cancelMailFileImport).mockResolvedValueOnce(false).mockResolvedValueOnce(true);
    const started = mailFileImport.start(client);
    reject(new CLIRunLost('Lost contact'));
    await started;
    expect(mailFileImport.state).toBe('running');
    expect(mailFileImport.lost).toBe(true);
    await mailFileImport.cancel(client);
    expect(mailFileImport.state).toBe('running');
    expect(mailFileImport.lost).toBe(true);
    expect(mailFileImport.error).toContain("can't confirm");
    await mailFileImport.cancel(client);
    expect(mailFileImport.state).toBe('unconfirmed');
  });

  it('reports an unconfirmed stop when the stream is lost after acceptance', async () => {
    const reject = pendingImport();
    vi.mocked(cancelMailFileImport).mockResolvedValue(true);
    const started = mailFileImport.start(client);
    await mailFileImport.cancel(client);
    reject(new CLIRunLost('Lost contact'));
    await started;
    expect(mailFileImport.state).toBe('unconfirmed');
  });
  it('returns to running and explains a rejected stop request', async () => {
    vi.useFakeTimers();
    const reject = pendingImport();
    vi.mocked(cancelMailFileImport).mockRejectedValue(new Error('Cannot stop the import'));
    const started = mailFileImport.start(client);
    const stopping = mailFileImport.cancel(client);
    try {
      await Promise.resolve();
      await Promise.resolve();
      expect(mailFileImport.state).toBe('running');
      expect(mailFileImport.error).toBe('Cannot stop the import');
    } finally {
      reject(new CLIRunError('import failed', '', ''));
      await started;
      await vi.runAllTimersAsync();
      await stopping;
    }
  });
  it('reports a confirmed interruption after the stop response is lost', async () => {
    const reject = pendingImport();
    vi.mocked(cancelMailFileImport).mockRejectedValue(new Error('Connection lost'));
    const started = mailFileImport.start(client);
    await mailFileImport.cancel(client);
    expect(mailFileImport.state).toBe('running');
    expect(mailFileImport.error).toBe('Connection lost');
    reject(new CLIRunError('interrupted', 'Partial progress', 'Stopped', true));
    await started;
    expect(mailFileImport.state).toBe('stopped');
    expect(mailFileImport.output).toBe('Partial progress');
    expect(mailFileImport.details).toBe('Stopped');
    expect(mailFileImport.error).toBe('');
  });
  it('ignores a late cancellation failure from an earlier import', async () => {
    vi.useFakeTimers();
    let failOldCancel!: (error: Error) => void;
    let finishNewCancel!: (accepted: boolean) => void;
    vi.mocked(cancelMailFileImport)
      .mockReturnValueOnce(new Promise((_resolve, reject) => { failOldCancel = reject; }))
      .mockReturnValueOnce(new Promise(resolve => { finishNewCancel = resolve; }));
    const failFirstImport = pendingImport();
    const first = mailFileImport.start(client);
    const oldCancel = mailFileImport.cancel(client);
    failFirstImport(new CLIRunError('disk full', '', 'disk full'));
    await Promise.resolve();
    expect(mailFileImport.state).toBe('failed');
    expect(mailFileImport.error).toBe('disk full');
    await first;
    const failSecondImport = pendingImport();
    const second = mailFileImport.start(client);
    const newCancel = mailFileImport.cancel(client);
    failOldCancel(new Error('old cancellation failed'));
    try {
      await Promise.resolve();
      await Promise.resolve();
      await vi.advanceTimersToNextTimerAsync();
      expect(cancelMailFileImport).toHaveBeenCalledTimes(2);
    } finally {
      failSecondImport(new CLIRunError('disk full', '', 'disk full'));
      finishNewCancel(true);
      await second;
      await vi.runAllTimersAsync();
      await Promise.all([oldCancel, newCancel]);
    }
  });
  it.each(['accepted first', 'interrupted first', 'completed'])('handles an import result while stopping: %s', async outcome => {
    let reject!: (error: Error) => void, complete!: (output: { stdout: string; stderr: string }) => void;
    vi.mocked(importMailFile).mockReturnValue(new Promise((resolve, fail) => { complete = resolve; reject = fail; }));
    let accept!: (value: boolean) => void;
    vi.mocked(cancelMailFileImport).mockReturnValue(new Promise(resolve => { accept = resolve; }));
    const started = mailFileImport.start(client);
    const stopping = mailFileImport.cancel(client);
    if (outcome === 'completed') {
      complete({ stdout: 'Import complete', stderr: '' });
      await started;
      expect(mailFileImport.state).toBe('done');
      accept(true);
      await stopping;
      return;
    }
    if (outcome === 'accepted first') { accept(true); await stopping; }
    reject(new CLIRunError('process exited', '', 'process exited', true));
    if (outcome === 'interrupted first') {
      await started;
      expect(mailFileImport.state).toBe('stopped');
      accept(true);
    }
    await Promise.all([started, stopping]);
    expect(mailFileImport.state).toBe('stopped');
    expect(mailFileImport.details).toBe('process exited');
  });

  it('retries cancellation until accepted', async () => {
    vi.useFakeTimers();
    const reject = pendingImport();
    vi.mocked(cancelMailFileImport).mockResolvedValueOnce(false).mockResolvedValueOnce(true);
    const started = mailFileImport.start(client);
    const stopping = mailFileImport.cancel(client);
    await vi.advanceTimersByTimeAsync(0);
    expect(cancelMailFileImport).toHaveBeenCalledTimes(1);
    await vi.advanceTimersToNextTimerAsync();
    await stopping;
    expect(cancelMailFileImport).toHaveBeenCalledTimes(2);
    reject(new CLIRunError('interrupted', '', '', true));
    await started;
  });
});

import { describe, expect, it } from 'vitest';
import { requireCompletedCLIRun } from './cli-run';

describe('requireCompletedCLIRun', () => {
  it.each([
    ['Error: reader@example.com and r.eader@example.com hold stored tokens\nRevoke access and re-add the account.\nCalendar and Drive need separate authorization.\n', 'reader@example.com and r.eader@example.com hold stored tokens\nRevoke access and re-add the account.\nCalendar and Drive need separate authorization.'],
    ['unrelated command output\n', 'exit status 1'],
  ])('shows the command error from stderr or the failure event', (stderr, expected) => {
    const stream = `${JSON.stringify({ type: 'stderr', data: stderr })}\n${JSON.stringify({ type: 'error', error: 'exit status 1' })}\n`;
    expect(() => requireCompletedCLIRun(stream)).toThrow(expected);
  });
  it('retains stdout and diagnostics on failure', () => {
    const stream = [{ type: 'stdout', data: 'Imported 2\n' }, { type: 'stderr', data: 'Could not save message: disk full\nError: import failed\n' }, { type: 'error', error: 'exit status 1' }].map(event => JSON.stringify(event)).join('\n');
    expect(() => requireCompletedCLIRun(stream)).toThrow(expect.objectContaining({ message: 'import failed', stdout: 'Imported 2\n', stderr: 'Could not save message: disk full\nError: import failed\n', interrupted: false }));
  });
  it.each([
    ['error event', [{ type: 'stdout', data: 'started\n' }, { type: 'error', error: 'embedding endpoint failed' }], /failed/i],
    ['failed completion', [{ type: 'complete', error: 'generation activation failed' }], /activation/i],
    ['interrupted import', [{ type: 'stdout', data: 'Import interrupted\n' }, { type: 'outcome', data: 'interrupted' }, { type: 'error', error: 'interrupted' }], /interrupted/i],
  ] as const)('rejects a streamed %s', (name, events, expected) => {
    const stream = events.map(event => JSON.stringify(event)).join('\n') + '\n';
    expect(() => requireCompletedCLIRun(stream)).toThrow(expect.objectContaining({ message: expect.stringMatching(expected), ...(name === 'interrupted import' ? { interrupted: true } : {}) }));
  });
});

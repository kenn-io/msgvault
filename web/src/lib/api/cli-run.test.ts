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
  it('retains stdout on failure', () => {
    const stream = [{ type: 'stdout', data: 'Imported 2\n' }, { type: 'stderr', data: 'Error: disk full\n' }, { type: 'error', error: 'exit status 1' }].map(event => JSON.stringify(event)).join('\n');
    try {
      requireCompletedCLIRun(stream);
      throw new Error('expected failure');
    } catch (error) {
      expect(error).toMatchObject({ message: 'disk full', stdout: 'Imported 2\n' });
    }
  });
  it.each([
    ['error event', [{ type: 'stdout', data: 'started\n' }, { type: 'error', error: 'embedding endpoint failed' }]],
    ['failed completion', [{ type: 'complete', error: 'generation activation failed' }]],
  ])('rejects a streamed %s', (_name, events) => {
    expect(() => requireCompletedCLIRun(events.map(event => JSON.stringify(event)).join('\n') + '\n')).toThrow(/failed|activation/i);
  });
});

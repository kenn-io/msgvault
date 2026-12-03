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
});

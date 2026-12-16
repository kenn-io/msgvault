export class CLIRunError extends Error {
  constructor(message: string, public readonly stdout: string, public readonly stderr: string, public readonly interrupted = false) {
    super(message);
  }
}

export class CLIRunLost extends Error {}

export const CONNECTION_LOST_MESSAGE = 'The connection to the import was lost.';

/** Returns what the command printed on stdout and stderr, throwing when it failed or never completed. */
export function readCompletedCLIRun(stream: string): { stdout: string; stderr: string } {
  let completed = false;
  let interrupted = false;
  let stderr = '';
  let stdout = '';
  for (const line of stream.split('\n')) {
    if (!line.trim()) continue;
    let event: {
      type?: unknown;
      error?: unknown;
      data?: unknown;
    };
    try {
      event = JSON.parse(line) as {
        type?: unknown;
        error?: unknown;
        data?: unknown;
      };
    } catch {
      throw new Error('The operation returned an invalid event stream.');
    }
    if (event.type === 'outcome' && event.data === 'interrupted') interrupted = true;
    if (event.type === 'stdout' && typeof event.data === 'string') stdout += event.data;
    if (event.type === 'stderr' && typeof event.data === 'string') stderr += event.data;
    if (
      event.type === 'error' ||
      event.type === 'failed' ||
      (event.type === 'complete' && typeof event.error === 'string' && event.error)
    ) {
      const errorStart = stderr.search(/^Error:/m);
      const detail = errorStart < 0 ? '' : stderr.slice(errorStart + 6).trim();
      throw new CLIRunError(detail || (typeof event.error === 'string' && event.error ? event.error : 'The operation failed.'), stdout, stderr, interrupted);
    }
    if (event.type === 'complete') completed = true;
  }
  if (!completed) throw new CLIRunLost(CONNECTION_LOST_MESSAGE);
  return { stdout, stderr };
}

export function requireCompletedCLIRun(stream: string): string {
  return readCompletedCLIRun(stream).stdout;
}

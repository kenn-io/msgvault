export function requireCompletedCLIRun(stream: string, label = 'Command'): string {
  let completed = false;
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
      throw new Error(`${label} returned an invalid event stream`);
    }
    if (event.type === 'stdout' && typeof event.data === 'string') stdout += event.data;
    if (event.type === 'stderr' && typeof event.data === 'string') stderr += event.data;
    if (
      event.type === 'error' ||
      event.type === 'failed' ||
      (event.type === 'complete' && typeof event.error === 'string' && event.error)
    ) {
      const errorStart = stderr.search(/^Error:/m);
      const detail = errorStart < 0 ? stderr.trim() : stderr.slice(errorStart + 6).trim();
      throw new Error(detail || (typeof event.error === 'string' && event.error ? event.error : `${label} failed`));
    }
    if (event.type === 'complete') completed = true;
  }
  if (!completed) throw new Error(`${label} did not complete`);
  return stdout;
}

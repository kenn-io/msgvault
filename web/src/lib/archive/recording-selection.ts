import { parseArchiveSelection } from './selection';

// A selection may carry the stable source identity of the message a link
// named, so a replacement that reused its archive ID never opens in its place.
const sourcePattern = /^[0-9a-f]{64}$/;

export function recordingSelection(messageID: number, source?: string): string {
  return source ? `recording:${messageID}@${source}` : `recording:${messageID}`;
}

function split(value: string | null): [string | null, string | undefined] {
  const at = value?.indexOf('@') ?? -1;
  if (!value || at < 0) return [value, undefined];
  const source = value.slice(at + 1);
  return sourcePattern.test(source) ? [value.slice(0, at), source] : [null, undefined];
}

export function parseRecordingSelection(value: string | null): number | undefined {
  return parseArchiveSelection(split(value)[0], 'recording:');
}

export function recordingSource(value: string | null): string | undefined {
  return parseRecordingSelection(value) === undefined ? undefined : split(value)[1];
}

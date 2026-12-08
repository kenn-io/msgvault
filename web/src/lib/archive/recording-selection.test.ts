import { describe, expect, it } from 'vitest';
import { parseRecordingSelection, recordingSelection, recordingSource } from './recording-selection';

describe('recording selection', () => {
  it('rejects a selection with a malformed source', () => {
    expect(recordingSelection(9, 'not-hex')).toBe('recording:9@not-hex');
    expect(parseRecordingSelection(recordingSelection(9, 'not-hex'))).toBeUndefined();
    expect(parseRecordingSelection('recording:9@not-hex')).toBeUndefined();
    expect(recordingSource('recording:9')).toBeUndefined();
  });
});

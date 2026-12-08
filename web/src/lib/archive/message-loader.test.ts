import { describe, expect, it, vi } from 'vitest';
import { createAPIClient } from '../api/client';
import { ArchiveMessageLoader } from './message-loader.svelte';
import { parseRecordingSelection, recordingSelection, recordingSource } from './recording-selection';

describe('ArchiveMessageLoader', () => {
  it.each([
    [async () => new Response(null, { status: 404 }), 'Message not found.', true],
    [async () => new Response(null, { status: 500 }), 'Could not load this message.', false],
    [async () => { throw new Error('Fetch failed'); }, 'Could not load this message.', false],
    [async () => Response.json({ error: 'unavailable', message: 'Archive temporarily unavailable.' }, { status: 503 }), 'Archive temporarily unavailable.', false],
  ] as const)('keeps default message errors', async (fetchFn, message, missing) => {
    const loader = new ArchiveMessageLoader();
    expect(await loader.load(createAPIClient(fetchFn), 9)).toBeUndefined();
    expect(loader.error).toBe(message);
    expect(loader.missing).toBe(missing);
  });
  it('ignores cancelled details and clears missing state when retried', async () => {
    let finish!: (value: Response) => void;
    const fetchFn = vi.fn<typeof fetch>()
      .mockImplementationOnce(() => new Promise(resolve => { finish = resolve; }))
      .mockResolvedValueOnce(Response.json({ error: 'not_found' }, { status: 404 }))
      .mockResolvedValueOnce(Response.json({ id: 10, conversation_id: 2 }));
    const client = createAPIClient(fetchFn);
    const loader = new ArchiveMessageLoader();
    const old = loader.load(client, 9);
    await loader.load(client, 10);
    expect((fetchFn.mock.calls[0][0] as Request).signal.aborted).toBe(true);
    expect(loader.missing).toBe(true);
    expect(loader.error).toBe('Message not found.');
    finish(Response.json({ id: 9, conversation_id: 2 }));
    await old;
    expect(loader.detail).toBeUndefined();
    await loader.load(client, 10);
    expect(loader.detail?.id).toBe(10);
    expect(loader.missing).toBe(false);
    expect(loader.error).toBe('');
    loader.cancel();
  });
  it('asks for the linked source identity', async () => {
    const source = 'a'.repeat(64);
    const fetchFn = vi.fn<typeof fetch>().mockResolvedValue(Response.json({ error: 'not_found', message: 'The original message is no longer in the archive' }, { status: 404 }));
    const loader = new ArchiveMessageLoader();
    const selection = recordingSelection(9, source);
    expect(await loader.load(createAPIClient(fetchFn), parseRecordingSelection(selection), recordingSource(selection))).toBeUndefined();
    expect(new URL((fetchFn.mock.calls[0][0] as Request).url).searchParams.get('source')).toBe(source);
    expect(loader.missing).toBe(true);
    expect(loader.error).toBe('The original message is no longer in the archive');
  });

});

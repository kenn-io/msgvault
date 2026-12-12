import { waitFor } from '@testing-library/svelte';
import { expect } from 'vitest';
import { mailFileImport } from './mail-file-import.svelte';

export async function resetMailFileImport() {
  mailFileImport.cancel();
  await waitFor(() => expect(mailFileImport.state).not.toBe('running'));
  mailFileImport.dismiss();
  mailFileImport.path = '';
  mailFileImport.email = '';
  mailFileImport.ended = 0;
}

/** An import stream that stays open until `finish` sends its last event or the request is aborted. */
export function openImportStream(request: Request) {
  let finish!: (event: string) => void;
  const response = new Response(new ReadableStream({
    start(controller) {
      finish = event => { controller.enqueue(new TextEncoder().encode(`${event}\n`)); controller.close(); };
      request.signal.addEventListener('abort', () => controller.error(new DOMException('Aborted', 'AbortError')));
    },
  }));
  return { response, finish };
}

import { waitFor } from '@testing-library/svelte';
import { expect } from 'vitest';
import { mailFileImport } from './mail-file-import.svelte';

const pending = new Set<(event: string) => void>();

export async function resetMailFileImport() {
  for (const finish of pending) finish('{"type":"failed","error":"test cleanup"}');
  if (mailFileImport.lost) mailFileImport.dismiss();
  await waitFor(() => expect(['running', 'stopping']).not.toContain(mailFileImport.state));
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
      finish = event => { pending.delete(finish); controller.enqueue(new TextEncoder().encode(`${event}\n`)); controller.close(); };
      pending.add(finish);
      request.signal.addEventListener('abort', () => controller.error(new DOMException('Aborted', 'AbortError')));
    },
  }));
  return { response, finish };
}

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
  mailFileImport.stoppedPath = undefined;
}

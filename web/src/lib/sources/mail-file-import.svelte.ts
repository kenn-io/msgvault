import type { APIClient } from '../api/client';
import { CLIRunError } from '../api/cli-run';
import { importMailFile } from './mail-file';

type State = 'idle' | 'running' | 'done' | 'failed' | 'stopped';

/** One mail-file import for the page's lifetime, so leaving Sources or closing Add source keeps it running and shows it on return. */
class MailFileImport {
  path = $state('');
  email = $state('');
  state = $state<State>('idle');
  /** What the importer printed, also when it failed. */
  output = $state('');
  error = $state('');
  /** Bumped when an attempt ends, whatever its outcome, so Sources reloads what it changed. */
  ended = $state(0);
  #controller?: AbortController;

  async start(client: APIClient): Promise<void> {
    if (this.state === 'running') return;
    const controller = new AbortController();
    this.#controller = controller;
    this.state = 'running';
    this.output = ''; this.error = '';
    let state: State = 'done', output = '', error = '';
    try {
      output = await importMailFile(client, this.path.trim(), this.email.trim(), controller.signal);
    } catch (err) {
      state = controller.signal.aborted ? 'stopped' : 'failed';
      if (err instanceof CLIRunError) output = err.stdout;
      error = err instanceof Error ? err.message : String(err);
    }
    if (this.#controller !== controller) return;
    this.#controller = undefined;
    this.state = state; this.output = output; this.error = error;
    this.ended++;
  }

  /** Stops the request; importing the same file again resumes from the importer's checkpoint. */
  cancel(): void {
    this.#controller?.abort();
  }

  dismiss(): void {
    if (this.state !== 'running') { this.state = 'idle'; this.output = ''; this.error = ''; }
  }

  /** Test hook: forgets the import and its fields. */
  reset(): void {
    this.cancel();
    this.#controller = undefined;
    this.path = ''; this.email = ''; this.state = 'idle'; this.output = ''; this.error = ''; this.ended = 0;
  }
}

export const mailFileImport = new MailFileImport();

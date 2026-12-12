import type { APIClient } from '../api/client';
import { CLIRunError } from '../api/cli-run';
import { importMailFile, mailFileNotFound, unquoteMailPath } from './mail-file';

type State = 'idle' | 'running' | 'done' | 'failed' | 'stopped';

/** One mail-file import for the page's lifetime, so leaving Sources or closing Add source keeps it running and shows it on return. */
class MailFileImport {
  path = $state('');
  email = $state('');
  state = $state<State>('idle');
  /** What the importer printed, also when it failed; `details` holds its warnings and errors. */
  output = $state('');
  error = $state('');
  details = $state('');
  /** Bumped when an attempt ends, whatever its outcome, so Sources reloads what it changed. */
  ended = $state(0);
  /** The file's name without its folder, from a quoted Windows or Unix path. */
  fileName = $derived(unquoteMailPath(this.path.trim()).split(/[\\/]/).pop()!);
  #controller?: AbortController;

  async start(client: APIClient): Promise<void> {
    if (this.state === 'running') return;
    const controller = new AbortController();
    this.#controller = controller;
    this.state = 'running';
    this.output = ''; this.error = ''; this.details = '';
    try {
      const { stdout, stderr } = await importMailFile(client, this.path.trim(), this.email.trim(), controller.signal);
      this.output = stdout;
      this.details = stderr.trim();
      this.state = 'done';
    } catch (err) {
      if (err instanceof CLIRunError) {
        this.output = err.stdout;
        this.details = err.stderr.trim();
      }
      const message = err instanceof Error ? err.message : String(err);
      this.error = mailFileNotFound(message) ?? message;
      this.state = controller.signal.aborted ? 'stopped' : 'failed';
    }
    this.ended++;
  }

  /** Stops the request; importing the same file again resumes from the importer's checkpoint. */
  cancel(): void {
    this.#controller?.abort();
  }

  dismiss(): void {
    this.state = 'idle'; this.output = ''; this.error = ''; this.details = '';
  }
}

export const mailFileImport = new MailFileImport();

import type { APIClient } from '../api/client';
import { CLIRunError, CLIRunLost } from '../api/cli-run';
import { createBrowserRequestID } from '../api/request-id';
import { cancelMailFileImport, importMailFile, mailFileNotFound, unquoteMailPath } from './mail-file';

type State = 'idle' | 'running' | 'stopping' | 'done' | 'failed' | 'stopped' | 'unconfirmed';

/** One mail-file import for the page's lifetime, so leaving Sources or closing Add source keeps it running and shows it on return. */
class MailFileImport {
  path = $state('');
  email = $state('');
  state = $state<State>('idle');
  /** What the importer printed, also when it failed; `details` holds its warnings and errors. */
  output = $state('');
  error = $state('');
  lost = $state(false);
  details = $state('');
  /** Bumped when an attempt ends, whatever its outcome, so Sources reloads what it changed. */
  ended = $state(0);
  /** The file's name without its folder, from a quoted Windows or Unix path. */
  fileName = $derived(unquoteMailPath(this.path.trim()).split(/[\\/]/).pop()!);
  #runId?: string;
  #stopAccepted = false;

  #finish(state: State): void {
    this.state = state;
    this.lost = false;
    this.#stopAccepted = false;
    this.ended++;
  }

  async start(client: APIClient): Promise<void> {
    if (this.state === 'running' || this.state === 'stopping') return;
    const runId = createBrowserRequestID();
    this.#runId = runId;
    this.lost = false;
    this.#stopAccepted = false;
    this.state = 'running';
    this.output = ''; this.error = ''; this.details = '';
    try {
      const { stdout, stderr } = await importMailFile(client, this.path.trim(), this.email.trim(), runId);
      this.output = stdout;
      this.details = stderr.trim();
      this.#finish('done');
    } catch (err) {
      if (err instanceof CLIRunLost) {
        if (this.#stopAccepted) this.#finish('unconfirmed');
        else { this.lost = true; this.error = err.message; }
        return;
      }
      if (err instanceof CLIRunError) {
        this.output = err.stdout;
        this.details = err.stderr.trim();
      }
      const message = err instanceof Error ? err.message : String(err);
      this.error = mailFileNotFound(message) ?? message;
      // Cancel may have changed the state while the import was awaiting its result.
      this.#finish((this.state as State) === 'stopping' && err instanceof CLIRunError && err.interrupted ? 'stopped' : 'failed');
    }
  }

  /** Request cancellation until the import registers or finishes. */
  async cancel(client: APIClient): Promise<void> {
    if (this.state !== 'running' || !this.#runId) return;
    const runId = this.#runId;
    this.state = 'stopping';
    this.error = '';
    while (this.state === 'stopping' && this.#runId === runId) {
      try {
        if (await cancelMailFileImport(client, runId)) {
          if (this.state === 'stopping' && this.#runId === runId) {
            this.#stopAccepted = true;
            if (this.lost) this.#finish('unconfirmed');
          }
          return;
        }
        if (this.lost && this.state === 'stopping' && this.#runId === runId) {
          this.error = "No running import was found for this request. It may have finished or never started. This page can't confirm which.";
          this.state = 'running';
          return;
        }
      } catch (err) {
        if (this.state === 'stopping' && this.#runId === runId) {
          this.error = err instanceof Error ? err.message : String(err);
          this.state = 'running';
        }
        return;
      }
      if (this.state === 'stopping' && this.#runId === runId) await new Promise(resolve => setTimeout(resolve, 1000));
    }
  }

  dismiss(): void {
    this.state = 'idle'; this.output = ''; this.error = ''; this.details = ''; this.lost = false; this.#stopAccepted = false;
  }
}

export const mailFileImport = new MailFileImport();

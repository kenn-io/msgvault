import type { APIClient } from '../api/client';
import { CLIRunError } from '../api/cli-run';
import { importMailFile, importSummary } from './mail-file';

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
  /** The finished import's sentence, fixed from the path as submitted. */
  summary = $state<string | undefined>();
  /** Bumped when an attempt ends, whatever its outcome, so Sources reloads what it changed. */
  ended = $state(0);
  #controller?: AbortController;
  /** The path of the last attempt stopped before it finished, whose next import resumes it. */
  stoppedPath?: string;

  async start(client: APIClient): Promise<void> {
    if (this.state === 'running') return;
    const controller = new AbortController();
    this.#controller = controller;
    this.state = 'running';
    this.output = ''; this.error = ''; this.details = ''; this.summary = undefined;
    const path = this.path.trim();
    try {
      const { stdout, stderr } = await importMailFile(client, path, this.email.trim(), controller.signal);
      this.output = stdout;
      this.summary = importSummary(stdout, stderr, path, this.stoppedPath === path);
      this.details = stderr.trim();
      this.state = 'done';
      this.stoppedPath = undefined;
    } catch (err) {
      if (err instanceof CLIRunError) {
        this.output = err.stdout;
        this.details = err.stderr.trim();
      }
      this.error = err instanceof Error ? err.message : String(err);
      this.state = controller.signal.aborted ? 'stopped' : 'failed';
      if (this.state === 'stopped') this.stoppedPath = path;
    }
    this.ended++;
  }

  /** Stops the request; importing the same file again resumes from the importer's checkpoint. */
  cancel(): void {
    this.#controller?.abort();
  }

  dismiss(): void {
    this.state = 'idle'; this.output = ''; this.error = ''; this.details = ''; this.summary = undefined;
  }
}

export const mailFileImport = new MailFileImport();

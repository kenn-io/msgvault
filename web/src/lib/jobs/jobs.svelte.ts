import { untrack } from 'svelte';
import { listSourceStatus } from '../api/generated/api/api';
import type { OperationLaneStatus, SourceStatus } from '../api/generated/models';
import type { APIClient } from '../api/client';
import type { OperationsController } from '../operations/controller.svelte';
import { mailFileImport } from '../sources/mail-file-import.svelte';
import { collectJobs, jobsHealth, type JobsHealth } from './jobs';

/**
 * What is running and which latest jobs still have errors. The status dot reads
 * `health`; `JobsPopover` lists `items`. Call `refresh()` on a timer and when
 * the popover opens.
 */
export class JobsStore {
  items = $derived.by(() => collectJobs(this.#sources ?? [], this.#kinds, (mailFileImport.state === 'running' || mailFileImport.state === 'stopping') ? mailFileImport.fileName : undefined));
  /** Both source and operation status have answered. */
  loaded = $derived.by(() => this.#sourceError !== undefined && (this.#operations.snapshot.statusReadable || Boolean(this.#operations.snapshot.statusError)));
  error = $derived.by(() => this.loaded && (this.#sourceError || this.#operations.snapshot.statusError ||
    this.#operations.snapshot.statusLanes.some(lane => lane.kinds.some(kind => kind.configured && kind.history_availability === 'unavailable')))
    ? 'Unable to refresh all job status.' : undefined);
  health = $derived.by<JobsHealth>(() => {
    const health = jobsHealth(this.items);
    return health !== 'ok' ? health : this.error || !this.loaded ? 'unavailable' : health;
  });
  sources = $derived.by(() => new Map((this.#sources ?? []).map(source => [String(source.id), { type: source.source_type, identifier: source.identifier, displayName: source.display_name }])));

  archiveUpgradePending = $state(false);
  #sources = $state<SourceStatus[]>();
  #kinds = $state<OperationLaneStatus[]>([]);
  #stopObserving: () => void;
  #sourceError = $state<boolean>();
  noSources = $derived(this.#sources?.length === 0);
  #operations: OperationsController;
  #client: APIClient;
  #controller?: AbortController;

  constructor(client: APIClient, operations: OperationsController) {
    this.#client = client;
    this.#operations = operations;
    this.#stopObserving = $effect.root(() => {
      $effect(() => {
        const kinds = this.#operations.snapshot.statusLanes.flatMap(lane => lane.kinds);
        this.#kinds = untrack(() => kinds.map(kind => {
          const previous = this.#kinds.find(candidate => candidate.kind === kind.kind);
          return kind.history_availability === 'unavailable'
            ? { ...kind, active: previous?.active, latest: previous?.latest }
            : kind;
        }));
      });
      // An ended import can add a source and change sync jobs on any page.
      let importsSeen = mailFileImport.ended;
      $effect(() => {
        if (mailFileImport.ended === importsSeen) return;
        importsSeen = mailFileImport.ended;
        untrack(() => void this.refresh(true));
      });
    });
  }

  async refresh(supersede = false): Promise<void> {
    this.#controller?.abort();
    const controller = (this.#controller = new AbortController());
    const options = { ...this.#client, signal: controller.signal };
    await Promise.all([
      listSourceStatus(undefined, options).catch(() => undefined).then(sources => {
        if (controller.signal.aborted) return;
        if (sources?.data) this.#sources = sources.data.sources;
        this.#sourceError = !sources?.data;
        if (sources?.response) this.archiveUpgradePending = sources.response.headers.get('X-Msgvault-Archive-Upgrade') === 'pending';
      }),
      this.#operations.refreshStatus(supersede),
    ]);
  }

  dispose(): void {
    this.#stopObserving();
    this.#controller?.abort();
  }
}

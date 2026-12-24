import {
  getCardDAVStatus as generatedGetCardDAVStatus,
  listCardDAVBooks as generatedListCardDAVBooks,
  listCardDAVRuns as generatedListCardDAVRuns,
  reconcileCardDAVParticipantBindings as generatedReconcileCardDAVParticipantBindings,
  syncCardDAV as generatedSyncCardDAV,
  updateCardDAVBookRoles as generatedUpdateCardDAVBookRoles,
} from '../api/generated/api/api';
import { SvelteMap } from 'svelte/reactivity';
import type { APIClient } from '../api/client';
import type {
  CardDAVBookResponse as GeneratedCardDAVBookResponse,
  CardDAVBookRolesRequest as GeneratedCardDAVBookRolesRequest,
  CardDAVParticipantBindingConflict,
  CardDAVRunResponse as GeneratedCardDAVRunResponse,
  CardDAVStatusResponse as GeneratedCardDAVStatusResponse,
} from '../api/generated/models';
type CardDAVStatus = GeneratedCardDAVStatusResponse;
type CardDAVRun = GeneratedCardDAVRunResponse;
type GeneratedBook = GeneratedCardDAVBookResponse;
export type CardDAVBookRoles = GeneratedCardDAVBookRolesRequest;
export type CardDAVBook = Pick<
  GeneratedBook,
  'id' | 'name' | 'connection' | 'account_id' | 'subscribed' | 'lookup_source' | 'write_target' | 'publish_policy' | 'needs_full_reconcile'
>;
interface VisibilityDocument {
  readonly hidden: boolean;
  addEventListener(type: 'visibilitychange', listener: () => void): void;
  removeEventListener(type: 'visibilitychange', listener: () => void): void;
}
const FIRST_PAGE_LIMIT = 25;
const MIN_POLL_MS = 500;
const MAX_POLL_MS = 8000;
// While idle, a scheduled connection is re-read so a queued scheduled sync shows up.
const IDLE_POLL_MS = 30_000;
export const CARDDAV_PAUSED_FOR_UPGRADE_MESSAGE =
  'CardDAV changes are paused until the archive upgrade finishes. Try again after it finishes; if this continues, check the daemon log.';
export function isCardDAVPausedForUpgrade(status: number, errorCode: string | undefined): boolean {
  return status === 503 && errorCode === 'carddav_paused_for_upgrade';
}
export class CardDAVController {
  status = $state<CardDAVStatus>();
  books = $state<CardDAVBook[]>([]);
  runs = $state<CardDAVRun[]>([]);
  nextBeforeID = $state<number>();
  statusLoading = $state(true);
  booksLoading = $state(true);
  runsLoading = $state(true);
  runsPageLoading = $state(false);
  syncPending = $state(false);
  bookPendingID = $state<number>();
  statusError = $state<string | null>(null);
  booksError = $state<string | null>(null);
  runsError = $state<string | null>(null);
  runsPageError = $state<string | null>(null);
  syncError = $state<string | null>(null);
  syncStatus = $state<string | null>(null);
  syncUnknown = $state(false);
  bindingConflicts = $state<number>();
  bookError = $state<string | null>(null);
  bookStatus = $state<string | null>(null);
  booksUnknown = $state(false);
  private readonly drafts = new SvelteMap<number, CardDAVBookRoles>();
  private readonly client: APIClient;
  private readonly visibilityDocument?: VisibilityDocument;
  private disposed = false;
  private generation = 1;
  private statusReadAbort?: AbortController;
  private booksReadAbort?: AbortController;
  private runsReadAbort?: AbortController;
  private pollAbort?: AbortController;
  private syncAbort?: AbortController;
  private bookMutationAbort?: AbortController;
  private pollTimer?: ReturnType<typeof setTimeout>;
  private pollGeneration = 1;
  private pollDelay = MIN_POLL_MS;
  private pollFingerprint = '';
  private statusCommitGeneration = 0;
  private successfulStatusCommitGeneration = 0;
  private syncKnownAfterStatusCommit?: number;
  private failedRunsCursor?: number;
  private readonly visibilityChanged = (): void => {
    if (this.visibilityDocument?.hidden) {
      this.stopPolling();
      return;
    }
    if (this.shouldPoll()) {
      this.pollDelay = MIN_POLL_MS;
      this.schedulePoll(MIN_POLL_MS);
    }
  };
  constructor(
    client: APIClient,
    visibilityDocument: VisibilityDocument | undefined = typeof document === 'undefined' ? undefined : document,
    private readonly connection?: string
  ) {
    this.client = client;
    this.visibilityDocument = visibilityDocument;
    visibilityDocument?.addEventListener('visibilitychange', this.visibilityChanged);
  }
  async load(): Promise<void> {
    await Promise.all([this.retryStatus(), this.refreshRuns()]);
  }
  // A summary requested during sync cannot establish the post-sync state.
  get statusRevision(): number | undefined {
    return this.syncPending ? undefined : this.statusCommitGeneration;
  }
  async refreshFromConnection(status: CardDAVStatus, revision: number | undefined): Promise<void> {
    if (this.disposed || this.syncPending || revision !== this.statusCommitGeneration) return;
    this.status ??= status;
    if (status.active || status.scheduled || status.queued_at || status.scheduler_running) {
      await this.retryStatus();
    } else {
      const statusCommit = ++this.statusCommitGeneration;
      this.status = status;
      this.statusLoading = false;
      this.statusError = null;
      this.pollFingerprint = statusFingerprint(status);
      this.recordSuccessfulStatusCommit(statusCommit);
    }
  }
  async retryStatus(): Promise<void> {
    const loaded = await this.readStatus(true);
    if (loaded && this.status?.available) {
      await this.loadBooks(false);
    } else if (!this.disposed && !this.booksReadAbort) {
      if (loaded) {
        this.books = [];
        this.booksError = null;
      }
      this.booksLoading = false;
    }
  }
  async retryBooks(): Promise<void> {
    await this.loadBooks(this.books.length > 0 || this.booksUnknown);
  }
  async retryRuns(): Promise<void> {
    if (this.runsPageError && this.failedRunsCursor !== undefined) {
      await this.loadRunsPage(this.failedRunsCursor);
      return;
    }
    await this.refreshRuns();
  }
  async refreshRuns(): Promise<boolean> {
    const context = this.generation;
    this.runsReadAbort?.abort();
    const requestController = new AbortController();
    this.runsReadAbort = requestController;
    this.runsLoading = this.runs.length === 0;
    this.runsError = null;
    this.runsPageError = null;
    this.failedRunsCursor = undefined;
    try {
      const { data } = await generatedListCardDAVRuns(
        { connection: this.connection, limit: FIRST_PAGE_LIMIT },
        {
          ...this.client,
          signal: requestController.signal,
        },
      );
      if (!this.current(context, requestController.signal)) return false;
      if (!data) {
        this.runsError = 'Unable to load CardDAV history.';
        return false;
      }
      this.runs = uniqueRuns(data.runs);
      this.nextBeforeID = data.next_before_id;
      return true;
    } catch {
      if (this.current(context, requestController.signal)) {
        this.runsError = 'Unable to load CardDAV history.';
      }
      return false;
    } finally {
      if (this.current(context)) {
        if (this.runsReadAbort === requestController) this.runsReadAbort = undefined;
        this.runsLoading = false;
      }
    }
  }
  async loadMoreRuns(): Promise<void> {
    if (this.runsPageLoading || this.nextBeforeID === undefined) return;
    await this.loadRunsPage(this.nextBeforeID);
  }
  setBookDraft(id: number, roles: CardDAVBookRoles): void {
    this.drafts.set(id, normalizedRoles(roles));
    this.bookError = null;
    this.bookStatus = null;
  }
  bookDraft(id: number): CardDAVBookRoles | undefined {
    const draft = this.drafts.get(id);
    return draft ? { ...draft } : undefined;
  }
  // A draft holds a publish policy only when the user chose one, so applying
  // another role leaves a newer policy on the server alone.
  rolesFor(book: CardDAVBook): CardDAVBookRoles {
    const draft = this.bookDraft(book.id);
    if (!draft) return rolesFromBook(book);
    return { ...draft, publish_policy: draft.write_target ? (draft.publish_policy ?? book.publish_policy) : undefined };
  }
  async setBookRoles(id: number, roles: CardDAVBookRoles): Promise<void> {
    const intended = normalizedRoles(roles);
    this.drafts.set(id, intended);
    if (!this.canSetBookRoles) return;
    const context = this.generation;
    this.bookMutationAbort?.abort();
    const requestController = new AbortController();
    this.bookMutationAbort = requestController;
    this.bookPendingID = id;
    this.bookError = null;
    this.bookStatus = null;
    let reconcile = false;
    let committed = false;
    try {
      const { data, error, response } = await generatedUpdateCardDAVBookRoles({ id: id }, intended, {
        ...this.client,
        signal: requestController.signal,
      });
      if (!this.current(context, requestController.signal)) return;
      if (data) {
        committed = true;
        reconcile = true;
        this.drafts.delete(id);
        this.bookStatus = 'Address-book roles saved. All books were refreshed.';
      } else if (isCardDAVPausedForUpgrade(response.status, error?.error)) {
        this.bookError = CARDDAV_PAUSED_FOR_UPGRADE_MESSAGE;
      } else if (response.status === 409 || response.status >= 500) {
        reconcile = true;
        this.bookError = 'Address-book roles may have changed. Current books were refreshed; review and apply again.';
      } else {
        this.bookError = 'Unable to save address-book roles.';
      }
    } catch {
      if (!this.current(context, requestController.signal)) return;
      reconcile = true;
      this.bookError = 'Address-book role result is uncertain. Current books were refreshed; review and apply again.';
    } finally {
      if (this.current(context)) {
        if (this.bookMutationAbort === requestController) this.bookMutationAbort = undefined;
      }
    }
    if (!this.current(context) || !reconcile) {
      if (this.current(context)) this.bookPendingID = undefined;
      return;
    }
    const loaded = await this.loadBooks(true);
    if (!loaded && this.current(context)) {
      this.booksUnknown = true;
      this.bookError = committed
        ? 'Address-book roles were saved, but current book state is unknown. Retry book state before editing.'
        : 'Address-book role result is uncertain and current book state is unknown. Retry book state before editing.';
    }
    if (this.current(context)) this.bookPendingID = undefined;
  }
  // A dry run lists the conflicts without changing any binding.
  async previewBindingConflicts(): Promise<CardDAVParticipantBindingConflict[]> {
    const { data } = await generatedReconcileCardDAVParticipantBindings({ dry_run: true, undo: false }, this.client);
    if (!data) throw new Error('CardDAV binding conflicts are unavailable');
    return data.conflict_details ?? [];
  }
  async sync(connection: string | undefined = this.connection): Promise<void> {
    if (!this.canSync || this.syncPending) return;
    this.statusCommitGeneration += 1;
    const context = this.generation;
    this.syncAbort?.abort();
    const requestController = new AbortController();
    this.syncAbort = requestController;
    this.syncPending = true;
    this.syncError = null;
    this.syncStatus = null;
    this.bindingConflicts = undefined;
    this.pollDelay = MIN_POLL_MS;
    this.schedulePoll(MIN_POLL_MS);
    let succeeded = false;
    let refreshBooks = false;
    let reconcile = false;
    try {
      const { data, error, response } = await generatedSyncCardDAV(
        { full: false, connection },
        {
          ...this.client,
          signal: requestController.signal,
        },
      );
      if (!this.current(context, requestController.signal)) return;
      if (data) {
        succeeded = data.status === undefined || data.status === 'succeeded';
        refreshBooks = succeeded || data.status === 'partial';
        reconcile = true;
        this.bindingConflicts = data.binding_conflicts;
        const publication = publicationSummary(data.publication_held);
        if (!succeeded) {
          const failed = (data.connections ?? []).filter((outcome) => outcome.status !== 'succeeded');
          const names = failed.map((outcome) => outcome.connection);
          const details = failed
            .filter((outcome) => outcome.error_code === 'publication_failed' && outcome.error_message)
            .map((outcome) => ` ${outcome.error_message}`)
            .join('');
          this.syncError = `CardDAV sync ${data.status}. Connections needing attention: ${names.join(', ')}.${details}${publication}`;
        }
        if (succeeded) {
          this.syncStatus = `CardDAV sync completed.${publication}`;
        }
      } else if (isCardDAVPausedForUpgrade(response.status, error?.error)) {
        this.syncError = CARDDAV_PAUSED_FOR_UPGRADE_MESSAGE;
      } else if (error?.error === 'carddav_publication_failed' && error.message) {
        reconcile = true;
        this.syncError = error.message;
      } else if (response.status === 409 || response.status >= 500) {
        reconcile = true;
        this.syncError = 'Unable to complete CardDAV sync. Current state was refreshed.';
      } else {
        this.syncError = 'Unable to start CardDAV sync.';
      }
    } catch {
      if (!this.current(context, requestController.signal)) return;
      reconcile = true;
      this.syncError = 'Unable to complete CardDAV sync. Current state was refreshed.';
    } finally {
      if (this.current(context)) {
        if (this.syncAbort === requestController) this.syncAbort = undefined;
      }
    }
    if (!this.current(context)) return;
    this.stopPolling();
    if (reconcile) {
      const [statusLoaded, runsLoaded] = await Promise.all([
        this.readStatus(false),
        this.refreshRuns(),
        ...(refreshBooks ? [this.loadBooks(true)] : []),
      ]);
      this.syncUnknown = !statusLoaded || !runsLoaded;
    }
    this.syncPending = false;
    if (this.shouldPoll()) this.schedulePoll(MIN_POLL_MS);
  }
  async retrySyncState(): Promise<void> {
    if (this.disposed || this.syncPending) return;
    const context = this.generation;
    const statusCommitFloor = this.statusCommitGeneration;
    this.syncKnownAfterStatusCommit = undefined;
    this.syncPending = true;
    const statusRead = this.readStatus(false);
    const reconciliationStatusCommit = this.statusCommitGeneration;
    const [statusLoaded, runsLoaded] = await Promise.all([statusRead, this.refreshRuns()]);
    if (!this.current(context)) return;
    const statusKnown = statusLoaded || this.successfulStatusCommitGeneration > statusCommitFloor;
    this.syncUnknown = !statusKnown || !runsLoaded;
    this.syncKnownAfterStatusCommit = runsLoaded && !statusKnown ? statusCommitFloor : undefined;
    this.syncPending = false;
    if (!this.syncUnknown) this.syncError = null;
    if (this.shouldPoll() && this.statusCommitGeneration === reconciliationStatusCommit) {
      this.schedulePoll(MIN_POLL_MS);
    }
  }
  get canSync(): boolean {
    return Boolean(
      !this.disposed &&
      !this.statusLoading &&
      !this.statusError &&
      this.status?.configured &&
      this.status.available &&
      this.status.credential_configured &&
      !this.syncUnknown &&
      !this.status.active &&
      !this.status.scheduler_running &&
      !this.syncPending,
    );
  }
  get canSetBookRoles(): boolean {
    return Boolean(
      !this.disposed &&
      !this.statusLoading &&
      !this.statusError &&
      !this.booksLoading &&
      !this.booksError &&
      this.status?.configured &&
      this.status.available &&
      this.status.credential_configured &&
      !this.booksUnknown &&
      this.bookPendingID === undefined,
    );
  }
  destroy(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.generation += 1;
    this.visibilityDocument?.removeEventListener('visibilitychange', this.visibilityChanged);
    this.stopPolling();
    this.statusReadAbort?.abort();
    this.booksReadAbort?.abort();
    this.runsReadAbort?.abort();
    this.syncAbort?.abort();
    this.bookMutationAbort?.abort();
  }
  private async readStatus(schedule: boolean): Promise<boolean> {
    const context = this.generation;
    const statusCommit = ++this.statusCommitGeneration;
    this.statusReadAbort?.abort();
    const requestController = new AbortController();
    this.statusReadAbort = requestController;
    this.statusLoading = true;
    this.statusError = null;
    try {
      const { data } = await generatedGetCardDAVStatus(
        this.connection ? { connection: this.connection } : undefined,
        {
          ...this.client,
          signal: requestController.signal,
        }
      );
      if (!this.currentStatusCommit(context, statusCommit, requestController.signal)) return false;
      if (!data) {
        this.statusError = 'Unable to load CardDAV status.';
        return false;
      }
      this.status = data;
      this.pollFingerprint = statusFingerprint(data);
      this.recordSuccessfulStatusCommit(statusCommit);
      return true;
    } catch {
      if (this.currentStatusCommit(context, statusCommit, requestController.signal)) {
        this.statusError = 'Unable to load CardDAV status.';
      }
      return false;
    } finally {
      if (schedule && this.currentStatusCommit(context, statusCommit, requestController.signal) && this.shouldPoll()) {
        this.pollDelay = MIN_POLL_MS;
        this.schedulePoll(MIN_POLL_MS);
      }
      if (this.current(context) && this.statusReadAbort === requestController) {
        this.statusReadAbort = undefined;
        this.statusLoading = false;
      }
    }
  }
  private async loadBooks(reconciliation: boolean): Promise<boolean> {
    const context = this.generation;
    this.booksReadAbort?.abort();
    const requestController = new AbortController();
    this.booksReadAbort = requestController;
    this.booksLoading = this.books.length === 0;
    this.booksError = null;
    try {
      const { data } = await generatedListCardDAVBooks(
        this.connection ? { connection: this.connection } : undefined,
        {
          ...this.client,
          signal: requestController.signal,
        }
      );
      if (!this.current(context, requestController.signal)) return false;
      if (!data) {
        this.booksError = 'Unable to load CardDAV address books.';
        this.booksUnknown = true;
        return false;
      }
      this.books = (data.books ?? []).map(safeBook);
      const liveIDs = new Set(this.books.map(({ id }) => id));
      for (const id of this.drafts.keys()) if (!liveIDs.has(id)) this.drafts.delete(id);
      this.booksUnknown = false;
      return true;
    } catch {
      if (this.current(context, requestController.signal)) {
        this.booksError = 'Unable to load CardDAV address books.';
        this.booksUnknown = true;
      }
      return false;
    } finally {
      if (this.current(context)) {
        if (this.booksReadAbort === requestController) this.booksReadAbort = undefined;
        this.booksLoading = false;
      }
    }
  }
  private async loadRunsPage(cursor: number): Promise<void> {
    const context = this.generation;
    this.runsReadAbort?.abort();
    const requestController = new AbortController();
    this.runsReadAbort = requestController;
    this.runsPageLoading = true;
    this.runsPageError = null;
    this.failedRunsCursor = cursor;
    try {
      const { data } = await generatedListCardDAVRuns(
        { connection: this.connection, limit: FIRST_PAGE_LIMIT, before_id: cursor },
        {
          ...this.client,
          signal: requestController.signal,
        },
      );
      if (!this.current(context, requestController.signal)) return;
      if (!data) {
        this.runsPageError = 'Unable to load more CardDAV history.';
        return;
      }
      this.runs = uniqueRuns([...this.runs, ...data.runs]);
      this.nextBeforeID = data.next_before_id;
      this.failedRunsCursor = undefined;
    } catch {
      if (this.current(context, requestController.signal)) {
        this.runsPageError = 'Unable to load more CardDAV history.';
      }
    } finally {
      if (this.current(context)) {
        if (this.runsReadAbort === requestController) this.runsReadAbort = undefined;
        this.runsPageLoading = false;
      }
    }
  }
  private hasWork(): boolean {
    return Boolean(this.status?.active || this.status?.queued_at || this.status?.scheduler_running || this.syncPending);
  }
  private shouldPoll(): boolean {
    return !this.disposed && !this.visibilityDocument?.hidden && Boolean(this.hasWork() || this.status?.scheduled);
  }
  private schedulePoll(delay: number): void {
    if (!this.shouldPoll()) return;
    if (!this.hasWork()) delay = Math.max(delay, IDLE_POLL_MS);
    if (this.pollTimer !== undefined) clearTimeout(this.pollTimer);
    const generation = ++this.pollGeneration;
    this.pollTimer = setTimeout(() => {
      this.pollTimer = undefined;
      void this.poll(generation);
    }, delay);
  }
  private async poll(generation: number): Promise<void> {
    if (this.disposed || generation !== this.pollGeneration || this.visibilityDocument?.hidden) return;
    const context = this.generation;
    const statusCommit = ++this.statusCommitGeneration;
    this.pollAbort?.abort();
    const requestController = new AbortController();
    this.pollAbort = requestController;
    const hadWork = this.hasWork();
    const priorLatest = this.status?.latest;
    try {
      const { data } = await generatedGetCardDAVStatus(
        this.connection ? { connection: this.connection } : undefined,
        {
          ...this.client,
          signal: requestController.signal,
        }
      );
      if (
        !this.currentStatusCommit(context, statusCommit, requestController.signal) ||
        generation !== this.pollGeneration
      )
        return;
      this.statusLoading = false;
      if (!data) {
        this.statusError = 'Unable to load CardDAV status.';
        this.pollDelay = Math.min(MAX_POLL_MS, this.pollDelay * 2);
        this.schedulePoll(this.pollDelay);
        return;
      }
      const becameAvailable = !this.status?.available && data.available;
      const fingerprint = statusFingerprint(data);
      const advanced = fingerprint !== this.pollFingerprint;
      this.status = data;
      this.statusError = null;
      this.pollFingerprint = fingerprint;
      this.recordSuccessfulStatusCommit(statusCommit);
      // A scheduled run can also start and finish between idle reads.
      const latestChanged = data.latest?.id !== priorLatest?.id || data.latest?.state !== priorLatest?.state;
      if ((hadWork || latestChanged) && !this.hasWork()) {
        this.stopPolling(false);
        this.schedulePoll(IDLE_POLL_MS);
        await Promise.all([...(data.available ? [this.loadBooks(true)] : []), this.refreshRuns()]);
        return;
      }
      if (this.shouldPoll()) {
        this.pollDelay = advanced ? MIN_POLL_MS : Math.min(MAX_POLL_MS, this.pollDelay * 2);
        this.schedulePoll(this.pollDelay);
      }
      if (becameAvailable) await this.loadBooks(false);
    } catch {
      if (
        !this.currentStatusCommit(context, statusCommit, requestController.signal) ||
        generation !== this.pollGeneration
      )
        return;
      this.statusLoading = false;
      this.statusError = 'Unable to load CardDAV status.';
      this.pollDelay = Math.min(MAX_POLL_MS, this.pollDelay * 2);
      this.schedulePoll(this.pollDelay);
    } finally {
      if (this.pollAbort === requestController) this.pollAbort = undefined;
    }
  }
  private stopPolling(invalidate = true): void {
    if (invalidate) this.pollGeneration += 1;
    if (this.pollTimer !== undefined) clearTimeout(this.pollTimer);
    this.pollTimer = undefined;
    this.pollAbort?.abort();
    this.pollAbort = undefined;
  }
  private current(generation: number, signal?: AbortSignal): boolean {
    return !this.disposed && this.generation === generation && !signal?.aborted;
  }
  private currentStatusCommit(generation: number, statusCommit: number, signal?: AbortSignal): boolean {
    return this.current(generation, signal) && this.statusCommitGeneration === statusCommit;
  }
  private recordSuccessfulStatusCommit(statusCommit: number): void {
    this.successfulStatusCommitGeneration = statusCommit;
    if (this.syncKnownAfterStatusCommit === undefined || statusCommit <= this.syncKnownAfterStatusCommit) return;
    this.syncKnownAfterStatusCommit = undefined;
    this.syncUnknown = false;
    this.syncError = null;
  }
}
function safeBook(book: GeneratedBook): CardDAVBook {
  return {
    id: book.id,
    name: book.name,
    connection: book.connection,
    account_id: book.account_id,
    subscribed: book.subscribed,
    lookup_source: book.lookup_source,
    write_target: book.write_target,
    publish_policy: book.publish_policy,
    needs_full_reconcile: book.needs_full_reconcile,
  };
}
function rolesFromBook(book: CardDAVBook): CardDAVBookRoles {
  return {
    subscribed: book.subscribed,
    lookup_source: book.lookup_source,
    write_target: book.write_target,
    publish_policy: book.publish_policy,
  };
}
function normalizedRoles(roles: CardDAVBookRoles): CardDAVBookRoles {
  return {
    subscribed: roles.subscribed || roles.write_target,
    lookup_source: roles.lookup_source,
    write_target: roles.write_target,
    publish_policy: roles.write_target ? roles.publish_policy : undefined,
  };
}
function publicationSummary(held = 0): string {
  return held ? ` Held back ${held.toLocaleString()} ${held === 1 ? 'person' : 'people'}.` : '';
}
function uniqueRuns(runs: CardDAVRun[]): CardDAVRun[] {
  const seen = new Set<number>();
  return runs.filter((run) => !seen.has(run.id) && Boolean(seen.add(run.id)));
}
function statusFingerprint(status: CardDAVStatus): string {
  const run = status.active;
  if (!run) return `idle:${status.queued_at ?? ''}:${status.scheduler_running}:${status.latest?.id ?? 0}:${status.latest?.state ?? ''}`;
  return [run.id, run.state, run.books, run.created, run.updated, run.removed].join(':');
}

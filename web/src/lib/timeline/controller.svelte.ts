import type { GetTimelineParams, TimelineCandidate, TimelineResult } from '../api/generated/models';
import type { APIClient } from '../api/client';
import { DirectoryController } from '../directory/controller.svelte';
import type { ExploreURLState, TimelineTab } from '../explore/models';
import { readTimeline, TimelineRequestError } from './api';
import { addDays, localDate } from './format';

export type { TimelineTab };
export type TimelineURLState = Pick<ExploreURLState, 'timelineTab' | 'timelineDate' | 'timelineWith' | 'timelineAround'>;
type TimelineCommit = (patch: Partial<TimelineURLState>) => void;

export const NEIGHBOR_MAX = 50;
const DEFAULT_NEIGHBORS = 5;

/**
 * Loads the timeline the URL describes. The tab, date, person, and anchor live
 * in URL state so reload and Back/Forward restore the view; results, errors,
 * and the people search stay here.
 */
export class TimelineController {
  tab = $state<TimelineTab>('day');
  date = $state('');
  personRef = $state('');
  anchor = $state('');
  before = $state(DEFAULT_NEIGHBORS);
  after = $state(DEFAULT_NEIGHBORS);
  personQuery = $state('');
  result = $state<TimelineResult | null>(null);
  candidates = $state<TimelineCandidate[]>([]);
  loading = $state(false);
  error = $state<string | null>(null);
  readonly directory: DirectoryController;
  private readonly commit: TimelineCommit;
  private abort: AbortController | undefined;
  private generation = 0;
  // The request on screen or in flight, and the one that produced `result`.
  private requestKey: string | null = null;
  private resultKey = '';
  private peopleSearched = false;

  constructor(private readonly client: APIClient, commit?: TimelineCommit) {
    this.directory = new DirectoryController(client);
    // Without a URL owner the controller keeps its own state.
    this.commit = commit ?? ((patch) => void this.applyURLState({ ...this.urlState(), ...patch }));
  }

  urlState(): TimelineURLState {
    return { timelineTab: this.tab, timelineDate: this.date, timelineWith: this.personRef, timelineAround: this.anchor };
  }

  /** Resolves when the load this state starts, if any, has settled. */
  applyURLState(state: TimelineURLState): Promise<void> {
    this.tab = state.timelineTab;
    this.date = state.timelineDate;
    this.personRef = state.timelineWith;
    this.anchor = state.timelineAround;
    return this.sync();
  }

  selectTab(tab: TimelineTab): void {
    this.navigate({ timelineTab: tab });
  }

  showDate(date: string): void {
    this.navigate({ timelineTab: 'day', timelineDate: date });
  }

  showToday(): void {
    this.showDate('');
  }

  /**
   * Steps from the chosen date. The view up to today spans several days, so it
   * steps from the edge of the days on screen, past them instead of into them.
   */
  stepDay(delta: -1 | 1): void {
    const shown = this.result?.mode === 'day' ? this.result.window : null;
    const edge = this.date || (shown ? (delta < 0 ? shown.from : shown.to) : localDate(new Date().toISOString(), 'UTC'));
    const next = addDays(edge, delta);
    if (next) this.showDate(next);
  }

  showPerson(reference: string): void {
    const trimmed = reference.trim();
    if (!trimmed) return;
    this.navigate({ timelineTab: 'person', timelineWith: trimmed });
  }

  chooseCandidate(candidate: TimelineCandidate): void {
    const reference = candidate.person_id && candidate.person_id > 0
      ? `person:${candidate.person_id}`
      : candidate.participant_id && candidate.participant_id > 0
        ? `participant:${candidate.participant_id}`
        : candidate.address;
    this.showPerson(reference);
  }

  showAround(reference: string): void {
    const trimmed = reference.trim();
    if (!trimmed) return;
    this.navigate({ timelineTab: 'around', timelineAround: trimmed });
  }

  setNeighbors(before: number, after: number): void {
    this.before = before;
    this.after = after;
    void this.sync();
  }

  searchPeople(query = this.personQuery): Promise<void> {
    this.personQuery = query;
    this.peopleSearched = true;
    this.directory.query = query;
    return this.directory.loadFirstPage();
  }

  /** Lists people for the Person tab once; later searches reuse the loaded list. */
  ensurePeople(): void {
    if (!this.peopleSearched) void this.searchPeople();
  }

  /** Reads the timeline on screen again, keeping it visible meanwhile. */
  reload(): Promise<void> {
    const request = this.request();
    return request ? this.load(request) : Promise.resolve();
  }

  cancel(): void {
    ++this.generation;
    this.abort?.abort();
    this.directory.destroy();
    this.peopleSearched = false;
    // A cancelled load must run again when the view returns. So must the view
    // up to today: by then the archive's day may have changed.
    if (this.loading || (this.tab === 'day' && !this.date)) this.requestKey = null;
    this.loading = false;
  }

  destroy(): void {
    this.cancel();
  }

  private navigate(patch: Partial<TimelineURLState>): void {
    const next = { ...this.urlState(), ...patch };
    const current = this.urlState();
    const unchanged = (Object.keys(next) as Array<keyof TimelineURLState>).every((key) => next[key] === current[key]);
    // Asking for what is already on screen reads it again instead of adding a history entry.
    if (unchanged && this.requestKey !== null) void this.reload();
    else this.commit(patch);
  }

  private request(): GetTimelineParams | null {
    if (this.tab === 'day') return { mode: 'day', ...(this.date ? { date: this.date } : {}) };
    if (this.tab === 'person') return this.personRef ? { mode: 'relationship', with: this.personRef } : null;
    return this.anchor ? { mode: 'anchor', around: this.anchor, before: this.before, after: this.after } : null;
  }

  private sync(): Promise<void> {
    const request = this.request();
    const key = request ? JSON.stringify(request) : '';
    if (key === this.requestKey) return Promise.resolve();
    if (request) return this.load(request);
    ++this.generation;
    this.abort?.abort();
    this.requestKey = key;
    this.resultKey = '';
    this.result = null;
    this.candidates = [];
    this.error = null;
    this.loading = false;
    return Promise.resolve();
  }

  private async load(request: GetTimelineParams): Promise<void> {
    this.abort?.abort();
    const abort = new AbortController();
    this.abort = abort;
    const generation = ++this.generation;
    const key = JSON.stringify(request);
    this.requestKey = key;
    this.loading = true;
    this.candidates = [];
    this.error = null;
    // The previous result stays on screen while the same kind of view loads;
    // a different view starts empty.
    if (this.result && this.result.mode !== request.mode) this.clearResult();
    try {
      const result = await readTimeline(this.client, request, abort.signal);
      if (abort.signal.aborted || generation !== this.generation) return;
      this.result = result;
      this.resultKey = key;
      // The search text has done its job once its person is on screen. It stays
      // beside a list of candidates, which it explains.
      if (request.mode === 'relationship' && this.personQuery.trim() === request.with) this.personQuery = '';
    } catch (cause: unknown) {
      if (abort.signal.aborted || generation !== this.generation) return;
      // Rows from another request would misrepresent the one that failed.
      if (this.resultKey !== key) this.clearResult();
      if (cause instanceof TimelineRequestError && cause.candidates.length > 0) {
        this.candidates = cause.candidates;
      } else {
        this.error = cause instanceof Error && cause.message ? cause.message : 'The timeline request failed.';
      }
    } finally {
      if (generation === this.generation) this.loading = false;
    }
  }

  private clearResult(): void {
    this.result = null;
    this.resultKey = '';
  }
}

import {
  getPersonFactSummary as generatedGetPersonFactSummary,
  listPersonFactClaims as generatedListPersonFactClaims,
  listPersonFactDecisions as generatedListPersonFactDecisions,
  listPersonFactEvidence as generatedListPersonFactEvidence,
  listPersonFactEvidenceStatusEvents as generatedListPersonFactEvidenceStatusEvents,
  listPersonFactPins as generatedListPersonFactPins,
  listPersonFactTargets as generatedListPersonFactTargets,
} from '../api/generated/api/api';
import { SvelteSet } from 'svelte/reactivity';
import type { APIClient } from '../api/client';
import type {
  AttributeDefinition,
  PersonFactClaim as GeneratedPersonFactClaim,
  PersonFactDecision as GeneratedPersonFactDecision,
  PersonFactEvidence as GeneratedPersonFactEvidence,
} from '../api/generated/models';
import { sentenceCase } from '../explore/labels';
import { encodeFactTargetRef } from './fact-target-ref';
import { displayClaimValue } from '../components/directory/attribute-value';
export const FACT_LEDGER_PAGE_LIMIT = 50;
export type FactLedgerSection = 'evidence' | 'claims' | 'decisions' | 'pins';
type PagedSection = Exclude<FactLedgerSection, 'pins'>;
export type FactClaimSensitivity = 'sensitive' | 'non_sensitive' | 'unknown';
export interface FactLedgerFocusRequest {
  key: string;
  contextGeneration: number;
  nonce: number;
}
type RawEvidence = GeneratedPersonFactEvidence;
type RawClaim = GeneratedPersonFactClaim;
type RawDecision = GeneratedPersonFactDecision;
export interface FactTargetOption {
  optionID: string;
  name: string;
  targetKey?: string;
  description: string;
  kind: string;
  valueType: string;
  cardinality: string;
  sensitive: boolean;
  readonly canonical: string;
}
export interface FactEvidenceRow {
  rowToken: string;
  sourceClass: string;
  directness: string;
  authority: string;
  identityScore: number;
  eventTime: string;
  recordedTime: string;
  supported: boolean;
  currentSupportLabel: string;
  createdAt: string;
  excerpt: string | null;
  readonly evidenceKey: string;
  readonly evidenceID: number;
}
export interface FactClaimRow {
  rowToken: string;
  kind: RawClaim['kind'];
  status: RawClaim['status'];
  submittedValue: string;
  displayValue: string;
  parsedValue?: unknown;
  targetKey?: string;
  targetKind: string;
  normalizedValue: string | null;
  relation: string;
  origin: string;
  validFrom: string | null;
  validUntil: string | null;
  reportedScore: number;
  createdAt: string;
  readonly targetCanonical: string | undefined;
  readonly claimKey: string;
  readonly evidenceIDs: readonly number[];
}
export interface FactDecisionRow {
  rowToken: string;
  displayValue: string;
  parsedValue: unknown;
  targetKind: string;
  action: string;
  reason: string;
  outcome: string | null;
  targetKey: string;
  targetCanonical: string | undefined;
  scoreMaxima: FactDecisionRow['score'] | null;
  score: {
    authority: number;
    confidence: number;
    corroboration: number;
    directness: number;
    freshness: number;
    sourceClass: number;
    total: number;
  };
  projectionKind: string | null;
  createdAt: string;
  readonly claimKey: string;
}
export interface FactPinRow {
  rowToken: string;
  pinned: boolean;
  kind: string;
  description: string;
  readonly targetCanonical: string | undefined;
}
export interface FactEvidenceStatusRow {
  supported: boolean;
  /** The source's standing and why it changed, in words: "In the archive · imported again", "Source deleted". */
  reasonLabel: string;
  createdAt: string;
}
interface PageState<T> {
  rows: T[];
  offset: number;
  loading: boolean;
  error: string | null;
  pageError: string | null;
  retryOffset?: number;
  endReached: boolean;
}
interface SimpleState<T> {
  rows: T[];
  loading: boolean;
  error: string | null;
}
interface Lane {
  abort?: AbortController;
  generation: number;
}
function pageState<T>(): PageState<T> {
  return { rows: [], offset: 0, loading: false, error: null, pageError: null, endReached: false };
}
const REASON_LABELS: Readonly<Record<string, string>> = {
  'source-deleted': 'Source deleted',
  'source-edited': 'Source edited',
  'scope-unlinked': 'Scope unlinked',
  'identity-reassigned': 'Identity reassigned',
  'source-reimported': 'Source reimported',
  'scope-relinked': 'Scope relinked',
};
export function evidenceStatusReasonLabel(reason: string): string {
  return REASON_LABELS[reason] ?? 'Support status changed';
}
export class FactLedgerController {
  active = $state(false);
  personID = $state<number | null>(null);
  selectedSection = $state<FactLedgerSection>('claims');
  selectedTargetOption = $state('all');
  targets = $state<FactTargetOption[]>([]);
  catalogLoading = $state(false);
  catalogError = $state<string | null>(null);
  evidence = $state<PageState<FactEvidenceRow>>(pageState());
  claims = $state<PageState<FactClaimRow>>(pageState());
  decisions = $state<PageState<FactDecisionRow>>(pageState());
  pins = $state<SimpleState<FactPinRow>>({ rows: [], loading: false, error: null });
  history = $state<PageState<FactEvidenceStatusRow>>(pageState());
  historyOpen = $state(false);
  historyTriggerToken = $state<string | null>(null);
  focusRequest = $state<FactLedgerFocusRequest | null>(null);
  exactFilter = $state<{ section: 'evidence' | 'decisions'; key: number | string } | null>(null);
  readonly revealedEvidence = new SvelteSet<string>();
  readonly revealedClaims = new SvelteSet<string>();
  private readonly client: APIClient;
  private disposed = false;
  private contextGeneration = 0;
  private focusNonce = 0;
  private targetByOption = new Map<string, FactTargetOption>();
  private historyEvidenceKey: string | undefined;
  private readonly lanes: Record<'catalog' | PagedSection | 'pins' | 'history', Lane> = {
    catalog: { generation: 0 },
    evidence: { generation: 0 },
    claims: { generation: 0 },
    decisions: { generation: 0 },
    pins: { generation: 0 },
    history: { generation: 0 },
  };
  constructor(client: APIClient) {
    this.client = client;
  }
  async readSummary(id: number, signal: AbortSignal) {
    const response = await generatedGetPersonFactSummary({ id }, { ...this.client, signal });
    if (!response.data) throw new Error('Summary unavailable');
    return response.data;
  }
  get initialLoading(): boolean {
    return (
      this.catalogLoading || this.evidence.loading || this.claims.loading || this.decisions.loading || this.pins.loading
    );
  }
  get selectedTarget(): string | undefined {
    return this.targetByOption.get(this.selectedTargetOption)?.canonical;
  }
  applyContext(active: boolean, personID: number | null, historyRestoration = false): void {
    if (this.disposed) return;
    const usablePerson = Number.isSafeInteger(personID) && (personID ?? 0) > 0 ? personID : null;
    const changed = this.active !== active || this.personID !== usablePerson || (active && historyRestoration);
    if (!changed) return;
    this.active = active;
    this.personID = active ? usablePerson : null;
    this.resetContext();
    if (!this.active || this.personID === null) return;
    const generation = this.contextGeneration;
    void this.loadCatalog(generation);
    void this.loadPage('evidence', 0, generation);
    void this.loadPage('claims', 0, generation);
    void this.loadPage('decisions', 0, generation);
    void this.loadPins(generation);
  }
  async selectSection(section: FactLedgerSection): Promise<void> {
    if (this.disposed || this.selectedSection === section) return;
    this.exactFilter = null;
    this.selectedSection = section;
    this.clearDisclosureAndDialog();
    if (section === 'pins') {
      if (this.active && this.personID !== null) await this.loadPins(this.contextGeneration);
      return;
    }
    this.clearPage(section);
    if (this.active && this.personID !== null) await this.loadPage(section, 0, this.contextGeneration);
  }
  async selectTarget(optionID: string): Promise<void> {
    if (optionID !== 'all' && !this.targetByOption.has(optionID)) return;
    if (this.selectedTargetOption === optionID) return;
    this.exactFilter = null;
    this.selectedTargetOption = optionID;
    this.clearDisclosureAndDialog();
    if (this.selectedSection === 'pins') return;
    this.clearPage(this.selectedSection);
    if (this.active && this.personID !== null) await this.loadPage(this.selectedSection, 0, this.contextGeneration);
  }
  async showDecision(claimKey: string, targetCanonical: string | undefined): Promise<void> {
    await this.showExact('decisions', claimKey, targetCanonical);
  }
  async showEvidence(evidenceID: number, targetCanonical: string | undefined): Promise<void> {
    await this.showExact('evidence', evidenceID, targetCanonical);
  }
  private async showExact(section: 'evidence' | 'decisions', key: number | string, targetCanonical: string | undefined): Promise<void> {
    if (!this.active || this.personID === null || this.disposed) return;
    this.selectedTargetOption = this.targets.find(target => target.canonical === targetCanonical)?.optionID ?? 'all';
    this.selectedSection = section;
    this.clearDisclosureAndDialog(section === 'decisions' ? String(key) : undefined);
    this.exactFilter = { section, key };
    this.clearPage(section);
    await this.loadPage(section, 0, this.contextGeneration);
  }
  async showAll(): Promise<void> {
    const section = this.exactFilter?.section;
    this.exactFilter = null;
    if (section) { this.clearDisclosureAndDialog(); this.clearPage(section); await this.loadPage(section, 0, this.contextGeneration); }
  }
  hasPrevious(section: PagedSection): boolean {
    return this[section].offset > 0;
  }
  hasNext(section: PagedSection): boolean {
    const page = this[section];
    return !page.endReached && page.rows.length === FACT_LEDGER_PAGE_LIMIT;
  }
  async nextPage(section: PagedSection): Promise<void> {
    const page = this[section];
    if (page.loading || !this.hasNext(section)) return;
    this.clearDisclosureAndDialog();
    await this.loadPage(section, page.offset + FACT_LEDGER_PAGE_LIMIT, this.contextGeneration);
  }
  async previousPage(section: PagedSection): Promise<void> {
    const page = this[section];
    if (page.loading || !this.hasPrevious(section)) return;
    this.clearDisclosureAndDialog();
    await this.loadPage(section, Math.max(0, page.offset - FACT_LEDGER_PAGE_LIMIT), this.contextGeneration);
  }
  async retrySection(section: FactLedgerSection): Promise<void> {
    if (!this.active || this.personID === null) return;
    if (section === 'pins') return this.loadPins(this.contextGeneration);
    const page = this[section];
    await this.loadPage(section, page.retryOffset ?? page.offset, this.contextGeneration);
  }
  async retryCatalog(): Promise<void> {
    if (this.active && this.personID !== null) await this.loadCatalog(this.contextGeneration);
  }
  revealEvidence(rowToken: string): void {
    if (this.evidence.rows.some((row) => row.rowToken === rowToken)) this.revealedEvidence.add(rowToken);
  }
  revealClaim(claimKey: string): void {
    if ([...this.claims.rows, ...this.decisions.rows].some((row) => row.claimKey === claimKey)) this.revealedClaims.add(claimKey);
  }
  claimSensitivity(row: Pick<FactClaimRow, 'targetCanonical'> & { targetKind?: string }): FactClaimSensitivity {
    // Promises are not catalog fields, and their wording comes from private
    // messages, so the owner reveals each one.
    if (row.targetKind === 'commitment') return 'sensitive';
    if (!row.targetCanonical) return 'unknown';
    const target = this.targets.find((candidate) => candidate.canonical === row.targetCanonical);
    if (!target) return 'unknown';
    return target.sensitive ? 'sensitive' : 'non_sensitive';
  }
  fieldName(row: { targetKey?: string; targetCanonical: string | undefined; targetKind?: string }, definitions: Pick<AttributeDefinition, 'universal_id' | 'label'>[] = []): string {
    if (row.targetKind === 'commitment') return 'Promise';
    return definitions.find(definition => definition.universal_id === row.targetKey)?.label
      ?? this.targets.find(target => target.canonical === row.targetCanonical)?.name
      ?? (row.targetCanonical?.startsWith('employment:') ? 'Work' : 'Unknown field');
  }
  async openEvidenceHistory(rowToken: string): Promise<void> {
    const row = this.evidence.rows.find((candidate) => candidate.rowToken === rowToken);
    if (!row || !this.active || this.personID === null) return;
    this.abortLane('history');
    this.history = pageState();
    this.historyOpen = true;
    this.historyTriggerToken = rowToken;
    this.historyEvidenceKey = row.evidenceKey;
    await this.loadHistory(0, this.contextGeneration);
  }
  closeEvidenceHistory(): void {
    this.abortLane('history');
    this.historyOpen = false;
    this.historyEvidenceKey = undefined;
    this.history = pageState();
    this.requestFocus(this.historyTriggerToken ? `history-trigger:${this.historyTriggerToken}` : 'evidence-heading');
    this.historyTriggerToken = null;
  }
  async nextHistoryPage(): Promise<void> {
    if (this.history.loading || !this.historyOpen || !this.hasHistoryNext) return;
    await this.loadHistory(this.history.offset + FACT_LEDGER_PAGE_LIMIT, this.contextGeneration);
  }
  async previousHistoryPage(): Promise<void> {
    if (this.history.loading || !this.historyOpen || this.history.offset === 0) return;
    await this.loadHistory(Math.max(0, this.history.offset - FACT_LEDGER_PAGE_LIMIT), this.contextGeneration);
  }
  async firstHistoryPage(): Promise<void> {
    if (this.history.loading || !this.historyOpen || this.history.offset === 0) return;
    await this.loadHistory(0, this.contextGeneration);
  }
  async retryHistory(): Promise<void> {
    if (!this.historyOpen) return;
    await this.loadHistory(this.history.retryOffset ?? this.history.offset, this.contextGeneration);
  }
  get hasHistoryNext(): boolean {
    return !this.history.endReached && this.history.rows.length === FACT_LEDGER_PAGE_LIMIT;
  }
  ownsFocusRequest(request: FactLedgerFocusRequest): boolean {
    return !this.disposed && request === this.focusRequest && request.contextGeneration === this.contextGeneration;
  }
  consumeFocusRequest(request: FactLedgerFocusRequest): void {
    if (this.ownsFocusRequest(request)) this.focusRequest = null;
  }
  destroy(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.active = false;
    this.personID = null;
    this.resetContext();
  }
  private resetContext(): void {
    this.exactFilter = null;
    ++this.contextGeneration;
    for (const name of Object.keys(this.lanes) as Array<keyof typeof this.lanes>) this.abortLane(name);
    this.selectedSection = 'claims';
    this.selectedTargetOption = 'all';
    this.targets = [];
    this.targetByOption.clear();
    this.catalogLoading = false;
    this.catalogError = null;
    this.evidence = pageState();
    this.claims = pageState();
    this.decisions = pageState();
    this.pins = { rows: [], loading: false, error: null };
    this.history = pageState();
    this.historyOpen = false;
    this.historyTriggerToken = null;
    this.historyEvidenceKey = undefined;
    this.focusRequest = null;
    this.revealedEvidence.clear();
    this.revealedClaims.clear();
  }
  private clearDisclosureAndDialog(keepClaim?: string): void {
    this.revealedEvidence.clear();
    const keepRevealed = keepClaim !== undefined && this.revealedClaims.has(keepClaim);
    this.revealedClaims.clear();
    if (keepRevealed) this.revealedClaims.add(keepClaim);
    if (this.historyOpen) this.closeEvidenceHistory();
    this.focusRequest = null;
  }
  private clearPage(section: PagedSection): void {
    this.abortLane(section);
    if (section === 'evidence') this.evidence = pageState();
    else if (section === 'claims') this.claims = pageState();
    else this.decisions = pageState();
  }
  private startLane(name: keyof typeof this.lanes): {
    abort: AbortController;
    generation: number;
  } {
    this.abortLane(name);
    const lane = this.lanes[name];
    const abort = new AbortController();
    lane.abort = abort;
    return { abort, generation: ++lane.generation };
  }
  private abortLane(name: keyof typeof this.lanes): void {
    const lane = this.lanes[name];
    lane.abort?.abort();
    lane.abort = undefined;
    ++lane.generation;
  }
  private owns(name: keyof typeof this.lanes, abort: AbortController, generation: number, context: number): boolean {
    const lane = this.lanes[name];
    return (
      !this.disposed &&
      context === this.contextGeneration &&
      !abort.signal.aborted &&
      lane.abort === abort &&
      lane.generation === generation
    );
  }
  private async loadCatalog(context: number): Promise<void> {
    const { abort, generation } = this.startLane('catalog');
    this.catalogLoading = true;
    this.catalogError = null;
    try {
      const response = await generatedListPersonFactTargets(
        { include_sensitive: true },
        {
          ...this.client,
          signal: abort.signal,
        },
      );
      if (!this.owns('catalog', abort, generation, context)) return;
      if (!response.data) {
        this.catalogError = "Couldn't load fields.";
        this.targets = [];
        return;
      }
      const targets: FactTargetOption[] = [];
      for (const raw of response.data.targets ?? []) {
        const canonical = encodeFactTargetRef(raw);
        if (
          !canonical ||
          typeof raw.description !== 'string' ||
          typeof raw.value_type !== 'string' ||
          typeof raw.cardinality !== 'string' ||
          typeof raw.sensitive !== 'boolean'
        )
          continue;
        targets.push({
          optionID: `target-${targets.length}`,
          // Jobs are "Work" on the person page, so Facts names them the same.
          name: raw.kind === 'employment' ? 'Work' : sentenceCase(raw.slug),
          targetKey: raw.key,
          description: raw.description,
          kind: raw.kind,
          valueType: raw.value_type,
          cardinality: raw.cardinality,
          sensitive: raw.sensitive,
          canonical,
        });
      }
      this.targets = targets;
      this.targetByOption = new Map(targets.map((target) => [target.optionID, target]));
      this.pins.rows = this.pins.rows.map((pin) => ({
        ...pin,
        description: targets.find((target) => target.canonical === pin.targetCanonical)?.description ?? pin.description,
      }));
    } catch {
      if (this.owns('catalog', abort, generation, context)) this.catalogError = "Couldn't load fields.";
    } finally {
      if (this.owns('catalog', abort, generation, context)) this.catalogLoading = false;
    }
  }
  private async loadPins(context: number): Promise<void> {
    const personID = this.personID;
    if (personID === null) return;
    const { abort, generation } = this.startLane('pins');
    this.pins.loading = true;
    this.pins.error = null;
    try {
      const response = await generatedListPersonFactPins(
        { id: personID },
        {
          ...this.client,
          signal: abort.signal,
        },
      );
      if (!this.owns('pins', abort, generation, context)) return;
      if (!response.data) {
        this.pins.rows = [];
        this.pins.error = "Couldn't load pins.";
        return;
      }
      this.pins.rows = (response.data.pins ?? []).map((pin, index) => {
        const canonical = encodeFactTargetRef(pin.target);
        const descriptor = this.targets.find((target) => target.canonical === canonical);
        return {
          rowToken: `pin-${index}`,
          pinned: pin.pinned,
          kind: pin.target.kind,
          description: descriptor?.description ?? 'Eligible fact target',
          targetCanonical: canonical,
        };
      });
    } catch {
      if (this.owns('pins', abort, generation, context)) { this.pins.rows = []; this.pins.error = "Couldn't load pins."; }
    } finally {
      if (this.owns('pins', abort, generation, context)) this.pins.loading = false;
    }
  }
  private async loadPage(section: PagedSection, targetOffset: number, context: number): Promise<void> {
    const personID = this.personID;
    if (personID === null) return;
    const page = this[section];
    const { abort, generation } = this.startLane(section);
    page.loading = true;
    page.error = null;
    page.pageError = null;
    page.retryOffset = undefined;
    const query = {
      ...(this.selectedTarget ? { target: this.selectedTarget } : {}),
      ...(this.exactFilter?.section === section ? (section === 'evidence' ? { evidence_id: Number(this.exactFilter.key) } : { claim_key: String(this.exactFilter.key) }) : {}),
      limit: FACT_LEDGER_PAGE_LIMIT,
      offset: targetOffset,
    };
    try {
      const response =
        section === 'evidence'
          ? await generatedListPersonFactEvidence({ id: personID }, query, {
              ...this.client,
              signal: abort.signal,
            })
          : section === 'claims'
            ? await generatedListPersonFactClaims({ id: personID }, query, {
                ...this.client,
                signal: abort.signal,
              })
            : await generatedListPersonFactDecisions({ id: personID }, query, {
                ...this.client,
                signal: abort.signal,
              });
      if (!this.owns(section, abort, generation, context)) return;
      if (!response.data) {
        this.failPage(section, targetOffset);
        return;
      }
      const rawRows =
        section === 'evidence'
          ? response.data.evidence
          : section === 'claims'
            ? response.data.claims
            : response.data.decisions;
      const projected =
        section === 'evidence'
          ? (rawRows as RawEvidence[]).map((row, index) => projectEvidence(row, targetOffset + index))
          : section === 'claims'
            ? (rawRows as RawClaim[]).map((row, index) => projectClaim(row, targetOffset + index))
            : (rawRows as RawDecision[]).map((row, index) => projectDecision(row, targetOffset + index));
      if (targetOffset > page.offset && projected.length === 0 && page.rows.length > 0) {
        page.endReached = true;
        page.retryOffset = undefined;
        this.requestFocus(`${section}-next`);
        return;
      }
      page.rows = projected as never[];
      page.offset = targetOffset;
      page.endReached = projected.length < FACT_LEDGER_PAGE_LIMIT;
      if (targetOffset === 0 && this.exactFilter?.section === section) {
        this.requestFocus(projected.length ? `${section === 'evidence' ? 'evidence' : 'decision'}:${this.exactFilter.key}` : `${section}-section`);
      }
      if (section === 'evidence') this.revealedEvidence.clear();
      if (section === 'claims') this.revealedClaims.clear();
    } catch {
      if (this.owns(section, abort, generation, context)) this.failPage(section, targetOffset);
    } finally {
      if (this.owns(section, abort, generation, context)) page.loading = false;
    }
  }
  /** Each failure is the notice's own sentence; the server's message stays out, so no private value reaches the page. */
  private failPage(section: PagedSection, targetOffset: number): void {
    const page = this[section];
    if (page.rows.length === 0 && page.offset === 0 && targetOffset === 0) page.error = `Couldn't load ${section}.`;
    else {
      page.pageError = `Couldn't load that page of ${section}.`;
      page.retryOffset = targetOffset;
    }
  }
  private requestFocus(key: string): void {
    this.focusRequest = { key, contextGeneration: this.contextGeneration, nonce: ++this.focusNonce };
  }
  private async loadHistory(targetOffset: number, context: number): Promise<void> {
    const personID = this.personID;
    const evidenceKey = this.historyEvidenceKey;
    if (personID === null || !evidenceKey || !this.historyOpen) return;
    const page = this.history;
    const { abort, generation } = this.startLane('history');
    page.loading = true;
    page.error = null;
    page.pageError = null;
    page.retryOffset = undefined;
    try {
      const response = await generatedListPersonFactEvidenceStatusEvents(
        { id: personID },
        { evidence_key: evidenceKey, limit: FACT_LEDGER_PAGE_LIMIT, offset: targetOffset },
        {
          ...this.client,
          signal: abort.signal,
        },
      );
      if (
        !this.owns('history', abort, generation, context) ||
        !this.historyOpen ||
        this.historyEvidenceKey !== evidenceKey
      )
        return;
      if (!response.data) {
        this.failHistory(targetOffset);
        return;
      }
      const rows = response.data.events.map((event) => ({
        supported: event.supported,
        reasonLabel: evidenceStatusReasonLabel(event.reason),
        createdAt: event.created_at,
      }));
      if (targetOffset > page.offset && rows.length === 0 && page.rows.length > 0) {
        page.endReached = true;
        return;
      }
      page.rows = rows;
      page.offset = targetOffset;
      page.endReached = rows.length < FACT_LEDGER_PAGE_LIMIT;
    } catch {
      if (this.owns('history', abort, generation, context)) this.failHistory(targetOffset);
    } finally {
      if (this.owns('history', abort, generation, context)) page.loading = false;
    }
  }
  private failHistory(targetOffset: number): void {
    if (this.history.rows.length === 0 && this.history.offset === 0 && targetOffset === 0)
      this.history.error = 'Unable to load support history.';
    else {
      this.history.pageError = 'Unable to load the requested support-history page.';
      this.history.retryOffset = targetOffset;
    }
  }
}
function projectEvidence(row: RawEvidence, index: number): FactEvidenceRow {
  return {
    rowToken: `evidence-${index}`,
    sourceClass: row.source_class,
    directness: row.directness,
    authority: row.authority,
    identityScore: row.identity_score,
    eventTime: row.event_time,
    recordedTime: row.recorded_time,
    supported: row.supported,
    currentSupportLabel: row.latest_status
      ? `${row.latest_status.supported ? 'Supported' : 'Unsupported'} — ${evidenceStatusReasonLabel(row.latest_status.reason)}`
      : 'No support status event',
    createdAt: row.created_at,
    excerpt: row.excerpt,
    evidenceKey: row.evidence_key,
    evidenceID: row.id,
  };
}
function projectClaim(row: RawClaim, index: number): FactClaimRow {
  const { parsedValue, displayValue } = claimValue(row.submitted_value, row.target.kind);
  return {
    rowToken: `claim-${index}`,
    kind: row.kind,
    status: row.status,
    submittedValue: row.submitted_value,
    displayValue,
    parsedValue,
    targetKey: row.target.key,
    targetKind: row.target.kind,
    normalizedValue: row.normalized_value ?? null,
    relation: row.relation,
    origin: row.origin,
    validFrom: row.valid_from ?? null,
    validUntil: row.valid_until ?? null,
    reportedScore: row.confidence.reported_score,
    createdAt: row.created_at,
    targetCanonical: encodeFactTargetRef(row.target),
    claimKey: row.claim_key,
    evidenceIDs: row.evidence_ids ?? [],
  };
}
function projectDecision(row: RawDecision, index: number): FactDecisionRow {
  const { parsedValue, displayValue } = claimValue(row.claim_value, row.target.kind);
  return {
    rowToken: `decision-${index}`,
    displayValue,
    parsedValue,
    targetKind: row.target.kind,
    action: row.action,
    reason: row.reason,
    outcome: row.outcome,
    targetKey: row.target.key,
    targetCanonical: encodeFactTargetRef(row.target),
    scoreMaxima: row.score_maxima ? { authority: row.score_maxima.authority, confidence: row.score_maxima.confidence, corroboration: row.score_maxima.corroboration, directness: row.score_maxima.directness, freshness: row.score_maxima.freshness, sourceClass: row.score_maxima.source_class, total: row.score_maxima.total } : null,
    score: {
      authority: row.score.authority,
      confidence: row.score.confidence,
      corroboration: row.score.corroboration,
      directness: row.score.directness,
      freshness: row.score.freshness,
      sourceClass: row.score.source_class,
      total: row.score.total,
    },
    projectionKind: row.projection?.kind ?? null,
    createdAt: row.created_at,
    claimKey: row.claim_key,
  };
}

export function claimValue(submitted: unknown, kind: string): { parsedValue: unknown; displayValue: string } {
  let parsedValue = submitted;
  if (typeof submitted === 'string') {
    try { parsedValue = JSON.parse(submitted); } catch { parsedValue = submitted; }
  }
  const numericToken = typeof submitted === 'string' && /^-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?$/.test(submitted.trim());
  return { parsedValue, displayValue: numericToken ? (submitted as string).trim() : readableValue(parsedValue, kind) };
}

function readableValue(value: unknown, kind: string): string {
  return typeof value === 'string' ? value.trim() ? value : 'Blank submission' : displayClaimValue(value, kind);
}

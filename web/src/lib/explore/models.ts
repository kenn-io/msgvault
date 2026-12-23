import type { RelationshipsHTTPRequest } from '../api/generated/models';
import type {
  DomainContextSummaryHTTPResponse as GeneratedDomainContextSummaryHTTPResponse,
  DomainSummary as GeneratedDomainSummary,
  EntryRow as GeneratedEntryRow,
  ExploreCacheUnavailableResponse as GeneratedExploreCacheUnavailableResponse,
  ExploreFileFact as GeneratedExploreFileFact,
  ExploreFilesHTTPResponse as GeneratedExploreFilesHTTPResponse,
  ExploreFilter as GeneratedExploreFilter,
  ExploreGroupDimension as GeneratedExploreGroupDimension,
  ExploreGroupRow as GeneratedExploreGroupRow,
  ExploreGroupsHTTPRequest as GeneratedExploreGroupsHTTPRequest,
  ExploreGroupsHTTPResponse as GeneratedExploreGroupsHTTPResponse,
  ExploreHTTPRequest as GeneratedExploreHTTPRequest,
  ExploreHTTPResponse as GeneratedExploreHTTPResponse,
  ExploreSort as GeneratedExploreSort,
  FileGroupsHTTPResponse as GeneratedFileGroupsHTTPResponse,
  FileMetadataResponse as GeneratedFileMetadataResponse,
  FileSearchHTTPRequest as GeneratedFileSearchHTTPRequest,
  FileSearchHTTPResponse as GeneratedFileSearchHTTPResponse,
  FileSearchRow as GeneratedFileSearchRow,
  IdentitySearchSort as GeneratedIdentitySearchSort,
  OperationRunDetailRelatedStatus as GeneratedOperationRunDetailRelatedStatus,
  OperationRunSummaryKind as GeneratedOperationKind,
  OperationRunSummaryLane as GeneratedOperationLane,
  OperationRunSummaryState as GeneratedOperationState,
  ParticipantContextSummaryHTTPResponse as GeneratedParticipantContextSummaryHTTPResponse,
  PersonCluster as GeneratedPersonCluster,
  PersonClusterEdge as GeneratedPersonClusterEdge,
  PersonFileProvenance as GeneratedPersonFileProvenance,
  PersonFileSearchHTTPRequest as GeneratedPersonFileSearchHTTPRequest,
  PersonFileSearchHTTPResponse as GeneratedPersonFileSearchHTTPResponse,
  PersonFileSearchRow as GeneratedPersonFileSearchRow,
  PersonIdentifier as GeneratedPersonIdentifier,
  PersonSummary as GeneratedPersonSummary,
  SearchProvenance as GeneratedSearchProvenance,
  SavedViewStateEnvelopeGroupingItem,
  SourceIdentitiesResponse as GeneratedSourceIdentitiesResponse,
  SourceIdentityResponse as GeneratedSourceIdentityResponse,
} from '../api/generated/models';
import { trimAttributeText } from '../directory/attribute-text';
import type { SettingsNavigationAuthority } from '../carddav/navigation';

export type EntryRow = GeneratedEntryRow;
export type ExploreCacheUnavailable = GeneratedExploreCacheUnavailableResponse;
export type ExploreFilter = GeneratedExploreFilter;
export type ExploreFilterDimension = ExploreFilter['dimension'];
export type ExploreFileFact = GeneratedExploreFileFact;
export type ExploreFilesResponse = GeneratedExploreFilesHTTPResponse;
export type FileMetadata = GeneratedFileMetadataResponse;
export type FileSearchRequest = GeneratedFileSearchHTTPRequest;
export type FileSearchResponse = GeneratedFileSearchHTTPResponse;
export type FileSearchRow = GeneratedFileSearchRow;
export type PersonFileSearchRequest = GeneratedPersonFileSearchHTTPRequest;
export type PersonFileSearchResponse = GeneratedPersonFileSearchHTTPResponse;
export type PersonFileSearchRow = GeneratedPersonFileSearchRow;
export type PersonFileProvenance = GeneratedPersonFileProvenance;
export type PersonFileDirection = NonNullable<PersonFileSearchRequest['directions']>[number];
export interface FileViewerTarget {
  occurred_at?: FileSearchRow['occurred_at'];
  containing_title?: FileSearchRow['containing_title'];
  participant_labels?: FileSearchRow['participant_labels'];
  mime_family?: FileSearchRow['mime_family'];
  id: FileSearchRow['id'];
  key?: FileSearchRow['key'];
  entry_key?: FileSearchRow['entry_key'];
  message_id?: FileSearchRow['message_id'];
  conversation_id?: FileSearchRow['conversation_id'];
  filename?: FileSearchRow['filename'];
  mime_type?: FileSearchRow['mime_type'];
  size_bytes?: FileSearchRow['size_bytes'];
}
export type FileGroupsResponse = GeneratedFileGroupsHTTPResponse;
export type FileSearchSort = {
  field: 'occurred_at' | 'filename' | 'size';
  direction: 'asc' | 'desc';
};
export type FileMIMEFamily = 'image' | 'pdf' | 'audio' | 'video' | 'text' | 'document' | 'archive' | 'other';
export type ExploreGroupDimension = SavedViewStateEnvelopeGroupingItem;
export type ExploreRequestGroupDimension = GeneratedExploreGroupDimension;
export type ExploreGroupRow = GeneratedExploreGroupRow;
export type ExploreGroupsResponse = GeneratedExploreGroupsHTTPResponse;
export type ExplorePredicate = GeneratedExploreHTTPRequest;
/**
 * Predicate for the groups listing: the shared explore predicate plus the
 * groups-only exact-key filter (see ExploreGroupsHTTPRequest.group_key).
 */
export type ExploreGroupsPredicate = ExplorePredicate & Pick<GeneratedExploreGroupsHTTPRequest, 'group_key' | 'sent_only' | 'timezone'>;
export type ExploreResponse = GeneratedExploreHTTPResponse;
export type ExploreSearchMode = NonNullable<ExplorePredicate['search_mode']>;
export type OperationStatusAuthority = Exclude<
  GeneratedOperationRunDetailRelatedStatus,
  'listSourceStatus' | 'getCardDAVStatus'
>;
export type ExploreSort = GeneratedExploreSort;

/** Semantic and hybrid search rank by relevance, so only they ignore the time order. */
export function ranksByRelevance(state: Pick<ExploreURLState, 'query' | 'searchMode'>): boolean {
  return state.query.trim() !== '' && (state.searchMode === 'semantic' || state.searchMode === 'hybrid');
}

/** The entry sort a request sends: the chosen time order, or newest first while relevance ranks the rows. */
export function requestSort(state: Pick<ExploreURLState, 'query' | 'searchMode' | 'sort'>): ExploreSort[] {
  return ranksByRelevance(state) ? [{ field: 'occurred_at', direction: 'desc' }] : state.sort;
}
export type SearchProvenance = GeneratedSearchProvenance;
export type SourceIdentitiesResponse = GeneratedSourceIdentitiesResponse;
export type SourceIdentityResponse = GeneratedSourceIdentityResponse;
export type IdentityDirection = 'any' | 'sender' | 'recipient';
export type PersonSummary = GeneratedPersonSummary;
export type PersonIdentifier = GeneratedPersonIdentifier;
export type PersonCluster = GeneratedPersonCluster;
export type PersonClusterEdge = GeneratedPersonClusterEdge;
export type DomainSummary = GeneratedDomainSummary;
export type PersonContextSummaryResponse = GeneratedParticipantContextSummaryHTTPResponse;
export type DomainContextSummaryResponse = GeneratedDomainContextSummaryHTTPResponse;
export type IdentitySearchSort = GeneratedIdentitySearchSort;

export type TimelineTab = 'day' | 'person' | 'around';

export type ExploreWorkspace =
  | 'everything'
  | 'timeline'
  | 'files'
  | 'relationships'
  | 'sources'
  | 'deletions'
  | 'settings';
export type OperationKind = GeneratedOperationKind;
export type OperationLane = GeneratedOperationLane;
export type OperationState = GeneratedOperationState;
export type IdentityReviewState = 'candidate' | 'conflict' | 'accepted' | 'rejected';
export type RelationshipFacet = 'people' | 'domains';
export type ExploreColumn = 'kind' | 'people' | 'title' | 'excerpt' | 'time' | 'attachments' | 'size';

export const DEFAULT_EXPLORE_COLUMNS: ExploreColumn[] = ['kind', 'people', 'title', 'excerpt', 'time', 'attachments'];

export interface ExploreScrollAnchor {
  key: string;
  offset: number;
  // Zero-based position of the row, so restoring can ask for that many rows.
  row?: number;
}

export const DUE_WITHIN_MAX = 3660;
export function validDueWithin(value: number): boolean {
  return Number.isInteger(value) && value >= 0 && value <= DUE_WITHIN_MAX;
}

/** Browser-restorable exploration context. Bulk selection is session-only. */
export interface ExploreURLState {
  schemaVersion: number;
  workspace: ExploreWorkspace;
  directoryQuery: string;
  directoryContactState: string;
  directoryCategory: string;
  directoryOrganization: string;
  directoryPrimaryChannel: string;
  directoryLastContactAfter: string;
  directoryLastContactBefore: string;
  directorySort: 'name' | 'last_contact_desc' | 'last_contact_asc';
  directoryPersonID: number | null;
  identityState: IdentityReviewState;
  query: string;
  searchMode: ExploreSearchMode;
  filters: ExploreFilter[];
  groupingChain: ExploreGroupDimension[];
  presentation: 'table' | 'timeline' | 'files' | 'conversations';
  sort: ExploreSort[];
  fileSort?: FileSearchSort;
  fileFilenameQuery: string;
  fileMIMEFamilies: FileMIMEFamily[];
  personFilePresentation: 'media' | 'files';
  personFileDirections: PersonFileDirection[];
  identityQuery?: string;
  identitySort?: IdentitySearchSort;
  analysisTarget?: string | null;
  selectedIdentifier?: string | null;
  relationshipFacet: RelationshipFacet;
  relationshipTarget: string | null;
  relationshipShowAll: boolean;
  relationshipCadence: NonNullable<RelationshipsHTTPRequest['cadence']> | '';
  relationshipDueWithinDays: number | null;
  relationshipFiles: boolean;
  relationshipSaved: boolean;
  peopleDuplicates: boolean;
  relationshipSort: 'closest' | 'recent' | 'name' | 'last_contact_asc';
  operationHistory: boolean;
  operationLane: '' | OperationLane;
  operationKind: '' | OperationKind;
  operationState: '' | OperationState;
  operationStartedFrom: string;
  operationStartedBefore: string;
  operationRunID: string | null;
  operationStatus: '' | OperationStatusAuthority;
  settingsAuthority: '' | SettingsNavigationAuthority;
  settingsCategory: string;
  timelineTab: TimelineTab;
  /** A local calendar date; empty shows the days up to today. */
  timelineDate: string;
  /** The person a Person timeline is with: `person:N`, `participant:N`, or typed text. */
  timelineWith: string;
  /** What an Around timeline centers on: an entry reference or a date. */
  timelineAround: string;
  columns: ExploreColumn[];
  columnWidths: Partial<Record<ExploreColumn, number>>;
  activeRow: string | null;
  selectedRow: string | null;
  inspectorPinned: boolean;
  conversationAnchor: string | null;
  conversationTitleAnchor: string | null;
  scrollAnchor: ExploreScrollAnchor | null;
  selection?: never;
  [futureField: string]: unknown;
}

export interface ExplicitExploreSelection {
  mode: 'explicit';
  rowKeys: string[];
}

export interface AllMatchingExploreSelection {
  mode: 'all_matching';
  predicate: ExplorePredicate;
  exclusions: string[];
  cacheRevision: string;
  searchProvenance: SearchProvenance;
  candidateSnapshotId?: string;
  /** Session-only identity proving which exact predicate produced this selection. */
  predicateFingerprint: string;
  /** Session-only monotonically increasing query generation. */
  resultGeneration: number;
}

export type ExploreSelection = ExplicitExploreSelection | AllMatchingExploreSelection;

/** Rows archived before typed message kinds existed are email records. */
export function isEmailMessageType(messageType: string): boolean {
  return messageType === '' || messageType === 'email';
}

/** Reads a saved identity direction the way the API does; undefined when it is not one. */
export function identityDirection(value: string | undefined): IdentityDirection | undefined {
  // Go lowers U+0130 to plain "i"; JS leaves a combining dot.
  const direction = value === undefined ? '' : trimAttributeText(value).replaceAll('\u0130', 'i').toLowerCase();
  return direction === 'any' || direction === 'sender' || direction === 'recipient' ? direction : undefined;
}

/** Returns the stored value of the one source filter whose trimmed values are all equal. */
export function singleSourceValue(filters: ExploreFilter[]): string | undefined {
  const sources = filters.filter((filter) => filter.dimension === 'source');
  const values = sources.length === 1 ? sources[0]!.values : [];
  return values.length > 0 && values.every((value) => trimAttributeText(value) === trimAttributeText(values[0]!)) ? values[0] : undefined;
}

/** Reads a filter ID the way the API does: trimmed, positive int64, "01" and "+1" allowed. */
export function filterID(value: string | undefined): bigint | undefined {
  const text = value === undefined ? undefined : trimAttributeText(value);
  if (text === undefined || !/^\+?\d+$/.test(text)) return undefined;
  const id = BigInt(text);
  return id > 0n && id <= 9223372036854775807n ? id : undefined;
}

export function sameFilterID(a: string | undefined, b: string | undefined): boolean {
  const id = filterID(a);
  return id !== undefined && id === filterID(b);
}

export interface ExploreResult {
  warnings?: string[];
  rows: EntryRow[];
  totalCount?: number;
  cacheRevision: string;
  searchProvenance: SearchProvenance;
  candidateSnapshotId?: string;
  candidatePoolSaturated: boolean;
  /** "active" when the backend narrowed a semantic or hybrid search to
   * active (non-deleted) messages; absent when no narrowing was declared. */
  searchDeletionScope?: string;
  nextCursor?: string;
}

export type ExploreGroupOverview = NonNullable<ExploreGroupsResponse['overview']>;

export interface ExploreGroupResult {
  overview?: ExploreGroupOverview;
  warnings?: string[];
  rows: ExploreGroupRow[];
  totalCount: number;
  cacheRevision: string;
  searchProvenance: SearchProvenance;
  candidateSnapshotId?: string;
  /** "active" when the backend narrowed a semantic or hybrid search to
   * active (non-deleted) messages; absent when no narrowing was declared. */
  searchDeletionScope?: string;
  nextCursor?: string;
}

export interface ExploreFilesResult {
  files: ExploreFileFact[];
  totalCount: number;
  cacheRevision: string;
  searchProvenance: SearchProvenance;
  candidateSnapshotId?: string;
  searchDeletionScope?: string;
  nextCursor?: string;
}

/** `refreshPending` marks a result the daemon served while it still prepares its analytical cache. */
export type ExploreLoadResult =
  { status: 'ready'; result: ExploreResult; refreshPending?: boolean; servedEngine?: string } | { status: 'unavailable'; unavailable: ExploreCacheUnavailable };

export type ExploreGroupLoadResult =
  { status: 'ready'; result: ExploreGroupResult; refreshPending?: boolean; servedEngine?: string } | { status: 'unavailable'; unavailable: ExploreCacheUnavailable };

export type ExploreFilesLoadResult =
  { status: 'ready'; result: ExploreFilesResult } | { status: 'unavailable'; unavailable: ExploreCacheUnavailable };

import { RelationshipsHTTPRequestCadence as Cadence } from '../api/generated/models/relationshipsHTTPRequestCadence';
import { normalizeCategory } from '../settings/layout';
import { SvelteSet } from 'svelte/reactivity';

import type {
  AllMatchingExploreSelection,
  ExploreColumn,
  ExploreFilter,
  ExploreGroupDimension,
  ExplorePredicate,
  ExploreScrollAnchor,
  ExploreSearchMode,
  ExploreSelection,
  ExploreSort,
  FileSearchSort,
  FileMIMEFamily,
  PersonFileDirection,
  ExploreURLState,
  ExploreWorkspace,
  IdentityReviewState,
  RelationshipFacet,
  OperationKind,
  OperationLane,
  OperationStatusAuthority,
  OperationState
} from './models';
import { validDueWithin, DEFAULT_EXPLORE_COLUMNS, identityDirection, requestSort, sameFilterID, singleSourceValue } from './models';
import { trimAttributeText } from '../directory/attribute-text';
import { isCalendarDate } from '../directory/dates';
import { isGroupingDimension, validateGroupingChain } from '../grouping/catalog';
import { canonicalFingerprint, hasValidSearchAuthority, predicateFingerprint } from './selection';
import { parseAttachmentSelection } from './attachment-authority';
import { parseRecordingSelection, recordingSelection } from '../archive/recording-selection';
import { ARCHIVE_MEETING_HISTORY_KEY, parseArchiveMeetingHistory, type ArchiveMeetingHistory } from '../meetings/archive-selection';
import { relationshipHistoryState } from '../relationships/reader-history';
import {
  normalizeSettingsNavigationAuthority,
  settingsNavigationTarget,
  type SettingsNavigationAuthority
} from '../carddav/navigation';
import {
  explicitSearchModeFromURL,
  rememberSearchMode,
  resolveInitialSearchMode,
  searchesByMeaning
} from '../search/modes';

const STATE_PARAMETER = 'explore';
const FILTER_DIMENSIONS = new Set([
  'conversation_scope',
  'inbox_state',
  'read_state',
  'account',
  'source',
  'identity',
  'participant',
  'domain',
  'mailing_list',
  'message_type',
  'kind',
  'after',
  'before',
  'deletion'
]);
const COLUMNS = new Set(['kind', 'people', 'title', 'excerpt', 'time', 'attachments', 'size']);
const TRANSIENT_HISTORY_FIELDS = [
  'columns',
  'columnWidths',
  'activeRow',
  'scrollAnchor'
] as const satisfies ReadonlyArray<keyof ExploreURLState>;
const RESTORATION_INVALIDATING_FIELDS = new Set<keyof ExploreURLState>([
  'workspace',
  'directoryQuery',
  'directoryContactState',
  'directoryCategory',
  'directoryOrganization',
  'directoryPrimaryChannel',
  'directoryLastContactAfter',
  'directoryLastContactBefore',
  'directorySort',
  'directoryPersonID',
  'peopleDuplicates',
  'identityState',
  'query',
  'searchMode',
  'filters',
  'groupingChain',
  'presentation',
  'sort',
  'fileSort',
  'fileFilenameQuery',
  'fileMIMEFamilies',
  'personFilePresentation',
  'personFileDirections',
  'identityQuery',
  'identitySort',
  'analysisTarget',
  'selectedIdentifier',
  'relationshipFacet',
  'relationshipTarget',
  'operationLane',
  'operationKind',
  'operationState',
  'operationStartedFrom',
  'operationStartedBefore',
  'operationStatus',
  'settingsAuthority',
  'settingsCategory',
  'timelineTab',
  'timelineDate',
  'timelineWith',
  'timelineAround'
]);
const TIMELINE_REFERENCE_MAX = 512;
const FILE_MIME_FAMILIES = new Set<FileMIMEFamily>([
  'image', 'pdf', 'audio', 'video', 'text', 'document', 'archive', 'other'
]);
const PERSON_FILE_DIRECTIONS = new Set<PersonFileDirection>(['from_person', 'to_person', 'group']);
const OPERATION_LANES = new Set<OperationLane>([
  'messages', 'person_facts', 'contacts', 'visual_attachments'
]);
const OPERATION_KINDS = new Set<OperationKind>([
  'carddav_sync',
  'message_embedding',
  'person_embedding',
  'person_enrichment',
  'person_sweep',
  'source_sync',
  'visual_embedding'
]);
const OPERATION_STATES = new Set<OperationState>([
  'cancelled', 'failed', 'partial', 'paused', 'queued', 'running', 'succeeded'
]);
const OPERATION_STATUS_AUTHORITIES = new Set<OperationStatusAuthority>([
  'getVisualAttachmentStatus'
]);
const OPERATION_KINDS_BY_LANE: Record<OperationLane, ReadonlySet<OperationKind>> = {
  messages: new Set(['source_sync', 'message_embedding']),
  person_facts: new Set(['person_sweep', 'person_embedding', 'person_enrichment']),
  contacts: new Set(['carddav_sync']),
  visual_attachments: new Set(['visual_embedding'])
};
const OPERATION_FILTER_FIELDS = [
  'operationLane',
  'operationKind',
  'operationState',
  'operationStartedFrom',
  'operationStartedBefore'
] as const satisfies ReadonlyArray<keyof ExploreURLState>;

const OPERATION_HISTORY_FIELDS: ReadonlySet<keyof ExploreURLState> = new Set([
  ...OPERATION_FILTER_FIELDS, 'operationHistory', 'operationRunID', 'operationStatus'
]);

export function navigationFingerprint(state: ExploreURLState): string {
  return canonicalFingerprint(Object.fromEntries(
    Object.entries(state).filter(([key]) => !OPERATION_HISTORY_FIELDS.has(key))
  ));
}

export const defaultExploreURLState: ExploreURLState = {
  schemaVersion: 2,
  workspace: 'everything',
  directoryQuery: '',
  directoryContactState: '',
  directoryCategory: '',
  directoryOrganization: '',
  directoryPrimaryChannel: '',
  directoryLastContactAfter: '',
  directoryLastContactBefore: '',
  directorySort: 'name',
  directoryPersonID: null,
  peopleDuplicates: false,
  identityState: 'candidate',
  query: '',
  searchMode: 'full_text',
  filters: [],
  groupingChain: [],
  presentation: 'table',
  sort: [{ field: 'occurred_at', direction: 'desc' }],
  fileSort: { field: 'occurred_at', direction: 'desc' },
  fileFilenameQuery: '',
  fileMIMEFamilies: [],
  personFilePresentation: 'files',
  personFileDirections: ['from_person'],
  identityQuery: '',
  identitySort: { field: 'activity_count', direction: 'desc' },
  analysisTarget: null,
  selectedIdentifier: null,
  relationshipFacet: 'people',
  relationshipTarget: null,
  relationshipShowAll: false,
  relationshipCadence: '',
  relationshipDueWithinDays: null,
  relationshipFiles: false,
  relationshipSaved: false,
  relationshipSort: 'closest',
  operationHistory: false,
  operationLane: '',
  operationKind: '',
  operationState: '',
  operationStartedFrom: '',
  operationStartedBefore: '',
  operationRunID: null,
  operationStatus: '',
  settingsAuthority: '',
  settingsCategory: 'overview',
  timelineTab: 'day',
  timelineDate: '',
  timelineWith: '',
  timelineAround: '',
  columns: [...DEFAULT_EXPLORE_COLUMNS],
  columnWidths: {},
  activeRow: null,
  selectedRow: null,
  inspectorPinned: true,
  conversationAnchor: null,
  conversationTitleAnchor: null,
  scrollAnchor: null
};

interface ExploreWindow {
  location: Pick<Location, 'href' | 'pathname' | 'search' | 'hash'>;
  history: Pick<History, 'state' | 'pushState' | 'replaceState' | 'go' | 'back'>;
  addEventListener(type: 'popstate', listener: () => void): void;
  removeEventListener(type: 'popstate', listener: () => void): void;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function freshDefaults(): ExploreURLState {
  return {
    ...defaultExploreURLState,
    filters: defaultExploreURLState.filters.map((filter) => ({
      ...filter,
      values: [...filter.values]
    })),
    groupingChain: [...defaultExploreURLState.groupingChain],
    sort: defaultExploreURLState.sort.map((sort) => ({ ...sort })),
    fileSort: defaultExploreURLState.fileSort ? { ...defaultExploreURLState.fileSort } : undefined,
    fileMIMEFamilies: [...defaultExploreURLState.fileMIMEFamilies],
    personFileDirections: [...defaultExploreURLState.personFileDirections],
    columns: [...defaultExploreURLState.columns],
    columnWidths: { ...defaultExploreURLState.columnWidths }
  };
}

function isFilter(value: unknown): value is ExploreFilter {
  return (
    isRecord(value) &&
    typeof value.dimension === 'string' &&
    FILTER_DIMENSIONS.has(value.dimension) &&
    Array.isArray(value.values) &&
    value.values.every((item) => typeof item === 'string')
  );
}

function filters(value: unknown): ExploreFilter[] {
  if (!Array.isArray(value) || !value.every(isFilter)) return [];
  const copied = value.map((filter) => ({ ...filter, values: [...filter.values] }));
  const sourceValue = singleSourceValue(copied);
  const identityFilters = copied.filter((filter) => filter.dimension === 'identity');
  const identity = identityFilters.length === 1 ? identityFilters[0] : undefined;
  // The API trims values and lower-cases the direction, so match that here.
  const validIdentity = identity !== undefined &&
    identity.values.length === 3 &&
    sameFilterID(identity.values[0], sourceValue) &&
    trimAttributeText(identity.values[1]!) !== '' &&
    identityDirection(identity.values[2]) !== undefined;
  return copied.filter((filter) => filter.dimension !== 'identity' || validIdentity);
}

function groups(value: unknown): ExploreGroupDimension[] {
  return validateGroupingChain(value);
}

function columns(value: unknown): ExploreColumn[] {
  return Array.isArray(value) && value.every((item) => COLUMNS.has(String(item)))
    ? ([...value] as ExploreColumn[])
    : [...DEFAULT_EXPLORE_COLUMNS];
}

function sorts(value: unknown): ExploreSort[] {
  return Array.isArray(value) && value.length === 1 &&
    value.every(
      (item) =>
        isRecord(item) && item.field === 'occurred_at' && (item.direction === 'desc' || item.direction === 'asc')
    )
    ? (value.map((item) => ({ field: item.field, direction: item.direction })) as ExploreSort[])
    : defaultExploreURLState.sort.map((sort) => ({ ...sort }));
}

function fileSort(value: unknown): FileSearchSort {
  return isRecord(value) &&
    (value.field === 'occurred_at' || value.field === 'filename' || value.field === 'size') &&
    (value.direction === 'asc' || value.direction === 'desc')
    ? { field: value.field, direction: value.direction }
    : { field: 'occurred_at', direction: 'desc' };
}

function fileMIMEFamilies(value: unknown): FileMIMEFamily[] {
  return Array.isArray(value) && value.every((item) =>
    typeof item === 'string' && FILE_MIME_FAMILIES.has(item as FileMIMEFamily))
    ? [...new Set(value)] as FileMIMEFamily[]
    : [];
}

function personFileDirections(value: unknown): PersonFileDirection[] {
  if (!Array.isArray(value) || value.length === 0 || !value.every((item) =>
    typeof item === 'string' && PERSON_FILE_DIRECTIONS.has(item as PersonFileDirection))) return ['from_person'];
  const selected = new Set(value as PersonFileDirection[]);
  return (['from_person', 'to_person', 'group'] as PersonFileDirection[])
    .filter((direction) => selected.has(direction));
}

function widths(value: unknown): Partial<Record<ExploreColumn, number>> {
  if (!isRecord(value)) return {};
  const result: Partial<Record<ExploreColumn, number>> = {};
  for (const [key, width] of Object.entries(value)) {
    if (COLUMNS.has(key) && typeof width === 'number' && Number.isFinite(width) && width > 0) {
      result[key as ExploreColumn] = width;
    }
  }
  return result;
}

function scrollAnchor(value: unknown): ExploreScrollAnchor | null {
  if (value === null) return null;
  return isRecord(value) && typeof value.key === 'string' && typeof value.offset === 'number'
    ? { key: value.key, offset: value.offset, ...(typeof value.row === 'number' ? { row: value.row } : {}) }
    : null;
}

function selectedRow(value: unknown): string | null {
  if (value === null) return null;
  if (typeof value !== 'string') return null;
  if (value.startsWith('recording:')) return parseRecordingSelection(value) === undefined ? null : value;
  if (!value.startsWith('attachment:')) return value;
  return parseAttachmentSelection(value) === undefined ? null : value;
}

function relationshipTargetValue(value: unknown): string | null {
  return typeof value === 'string' &&
    (/^cluster:\d+$/.test(value) || /^domain:\S+$/.test(value))
    ? value
    : null;
}

function directoryPersonID(value: unknown): number | null {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0 ? value : null;
}

function directoryDay(value: unknown): string {
  return typeof value === 'string' && isCalendarDate(value) ? value : '';
}

function timelineReference(value: unknown): string {
  if (typeof value !== 'string') return '';
  const trimmed = value.trim();
  return trimmed.length <= TIMELINE_REFERENCE_MAX ? trimmed : '';
}

function operationDateBound(value: unknown): string {
  if (typeof value !== 'string' ||
    !/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{0,8}[1-9])?Z$/.test(value)) return '';
  const parsed = Date.parse(value);
  if (!Number.isFinite(parsed)) return '';
  const match = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})/.exec(value);
  if (!match) return '';
  const [, year, month, day, hour, minute, second] = match;
  const date = new Date(parsed);
  return date.getUTCFullYear() === Number(year) &&
    date.getUTCMonth() + 1 === Number(month) &&
    date.getUTCDate() === Number(day) &&
    date.getUTCHours() === Number(hour) &&
    date.getUTCMinutes() === Number(minute) &&
    date.getUTCSeconds() === Number(second)
    ? value
    : '';
}

function operationDateSortKey(value: string): string {
  const match = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d+))?Z$/.exec(value);
  if (!match) return '';
  const [, year, month, day, hour, minute, second, fraction = ''] = match;
  return `${year}${month}${day}${hour}${minute}${second}${fraction.padEnd(9, '0')}`;
}

function operationRunID(value: unknown): string | null {
  return typeof value === 'string' && value.length <= 4096 &&
    /^op2\.[a-f0-9]{32}\.[A-Za-z0-9_-]+$/.test(value)
    ? value
    : null;
}

// Authority links select their setting; old category links select its new home.
function settingsCategory(value: unknown, authority: SettingsNavigationAuthority | ''): string {
  const target = settingsNavigationTarget(authority);
  if (target) return target.categoryID;
  return normalizeCategory(typeof value === 'string' ? value : 'overview');
}

function legacyRelationshipTarget(
  analysisTarget: string | null,
  facet: RelationshipFacet
): string | null {
  if (analysisTarget === null) return null;
  if (facet === 'people' && analysisTarget.startsWith('person:')) {
    return relationshipTargetValue(`cluster:${analysisTarget.slice('person:'.length)}`);
  }
  if (facet === 'domains' && analysisTarget.startsWith('domain:')) {
    return relationshipTargetValue(analysisTarget);
  }
  return null;
}

function normalize(value: unknown): ExploreURLState {
  if (!isRecord(value)) return freshDefaults();
  const {
    selection: _selection,
    bulkSelection: _bulkSelection,
    operationCursor: _operationCursor,
    ...knownAndFuture
  } = value;
  const searchMode =
    value.searchMode === 'full_text' ||
    value.searchMode === 'semantic' ||
    value.searchMode === 'hybrid'
      ? value.searchMode
      : defaultExploreURLState.searchMode;
  const presentation =
    value.presentation === 'table' ||
    value.presentation === 'timeline' ||
    value.presentation === 'files' ||
    value.presentation === 'conversations'
      ? value.presentation
      : defaultExploreURLState.presentation;
  const legacyFacet: RelationshipFacet | undefined =
    value.workspace === 'people' || value.workspace === 'directory' ? 'people' : value.workspace === 'domains' ? 'domains' : undefined;
  const workspace = value.workspace === 'everything' || value.workspace === 'timeline' || value.workspace === 'settings' ||
    value.workspace === 'files' || value.workspace === 'relationships' ||
    value.workspace === 'sources' ||
    value.workspace === 'deletions'
    ? value.workspace
    : legacyFacet || value.workspace === 'directory' || value.workspace === 'directory_review' ? 'relationships' : value.workspace === 'operations' ? 'settings' : 'everything';
  const filesView = workspace === 'files' || (workspace === 'everything' && presentation === 'files');
  const normalizedWorkspace = filesView ? 'files' : workspace;
  const normalizedPresentation = filesView
    ? 'files'
    : presentation === 'files' ? defaultExploreURLState.presentation : presentation;
  const analysisTarget = typeof value.analysisTarget === 'string' &&
    (/^person:[1-9][0-9]*$/.test(value.analysisTarget) || /^domain:[a-z0-9.-]+$/.test(value.analysisTarget))
    ? value.analysisTarget : null;
  const relationshipFacet: RelationshipFacet = legacyFacet ??
    (value.relationshipFacet === 'people' || value.relationshipFacet === 'domains'
      ? value.relationshipFacet
      : 'people');
  const relationshipTarget = legacyFacet
    ? legacyRelationshipTarget(analysisTarget, legacyFacet)
    : relationshipTargetValue(value.relationshipTarget);
  const identityState: IdentityReviewState =
    value.identityState === 'conflict' || value.identityState === 'accepted' || value.identityState === 'rejected'
      ? value.identityState
      : 'candidate';
  const settingsAuthority = normalizeSettingsNavigationAuthority(value.settingsAuthority);
  const operationLane = typeof value.operationLane === 'string' &&
    OPERATION_LANES.has(value.operationLane as OperationLane)
    ? value.operationLane as OperationLane
    : '';
  const candidateOperationKind = typeof value.operationKind === 'string' &&
    OPERATION_KINDS.has(value.operationKind as OperationKind)
    ? value.operationKind as OperationKind
    : '';
  const operationKind = operationLane !== '' && candidateOperationKind !== '' &&
    !OPERATION_KINDS_BY_LANE[operationLane].has(candidateOperationKind)
    ? ''
    : candidateOperationKind;
  const operationState = typeof value.operationState === 'string' &&
    OPERATION_STATES.has(value.operationState as OperationState)
    ? value.operationState as OperationState
    : '';
  const operationStatus = typeof value.operationStatus === 'string' &&
      OPERATION_STATUS_AUTHORITIES.has(value.operationStatus as OperationStatusAuthority)
      ? value.operationStatus as OperationStatusAuthority
      : '';
  let operationStartedFrom = operationDateBound(value.operationStartedFrom);
  let operationStartedBefore = operationDateBound(value.operationStartedBefore);
  if (operationStartedFrom !== '' && operationStartedBefore !== '' &&
    operationDateSortKey(operationStartedFrom) >= operationDateSortKey(operationStartedBefore)) {
    operationStartedFrom = '';
    operationStartedBefore = '';
  }

  return {
    ...knownAndFuture,
    schemaVersion: value.schemaVersion === 1
      ? defaultExploreURLState.schemaVersion
      : typeof value.schemaVersion === 'number' && Number.isSafeInteger(value.schemaVersion)
        ? value.schemaVersion
        : defaultExploreURLState.schemaVersion,
    workspace: normalizedWorkspace,
    directoryQuery: typeof value.directoryQuery === 'string' ? value.directoryQuery : '',
    directoryContactState: typeof value.directoryContactState === 'string' ? value.directoryContactState : '',
    directoryCategory: typeof value.directoryCategory === 'string' ? value.directoryCategory : '',
    directoryOrganization: typeof value.directoryOrganization === 'string' ? value.directoryOrganization : '',
    directoryPrimaryChannel: typeof value.directoryPrimaryChannel === 'string' ? value.directoryPrimaryChannel : '',
    directoryLastContactAfter: directoryDay(value.directoryLastContactAfter),
    directoryLastContactBefore: directoryDay(value.directoryLastContactBefore),
    directorySort: value.directorySort === 'last_contact_desc' || value.directorySort === 'last_contact_asc' ? value.directorySort : 'name',
    directoryPersonID: directoryPersonID(value.directoryPersonID),
    identityState,
    peopleDuplicates: value.peopleDuplicates === true || value.workspace === 'directory_review' && value.reviewKind !== 'fact' && value.reviewKind !== 'relationship',
    query: typeof value.query === 'string' ? value.query : '',
    searchMode,
    filters: filters(value.filters),
    groupingChain: groups(value.groupingChain),
    presentation: normalizedPresentation,
    sort: sorts(value.sort),
    fileSort: fileSort(value.fileSort),
    fileFilenameQuery: value.schemaVersion === 2 && typeof value.fileFilenameQuery === 'string'
      ? value.fileFilenameQuery
      : '',
    fileMIMEFamilies: value.schemaVersion === 2 ? fileMIMEFamilies(value.fileMIMEFamilies) : [],
    personFilePresentation: value.personFilePresentation === 'media' ? 'media' : 'files',
    personFileDirections: personFileDirections(value.personFileDirections),
    identityQuery: value.workspace === 'directory' && typeof value.directoryQuery === 'string' ? value.directoryQuery : typeof value.identityQuery === 'string' ? value.identityQuery : '',
    identitySort: isRecord(value.identitySort) &&
      (value.identitySort.field === 'activity_count' || value.identitySort.field === 'latest_at' || value.identitySort.field === 'display_label') &&
      (value.identitySort.direction === 'asc' || value.identitySort.direction === 'desc')
      ? { field: value.identitySort.field, direction: value.identitySort.direction }
      : { field: 'activity_count', direction: 'desc' },
    analysisTarget,
    selectedIdentifier: typeof value.selectedIdentifier === 'string' ? value.selectedIdentifier : null,
    relationshipFacet,
    relationshipTarget,
    relationshipShowAll: value.relationshipShowAll === true,
    relationshipCadence: Object.values(Cadence).some(cadence => cadence === value.relationshipCadence) ? value.relationshipCadence as ExploreURLState['relationshipCadence'] : '',
    relationshipDueWithinDays: value.relationshipCadence === 'due' && typeof value.relationshipDueWithinDays === 'number' && validDueWithin(value.relationshipDueWithinDays) ? value.relationshipDueWithinDays : null,
    relationshipFiles: value.relationshipFiles === true,
    relationshipSaved: value.relationshipSaved === true || value.workspace === 'directory',
    relationshipSort: value.workspace === 'directory' ? value.directorySort === 'last_contact_asc' ? 'last_contact_asc' : value.directorySort === 'last_contact_desc' ? 'recent' : 'name' : value.relationshipSort === 'name' || value.relationshipSort === 'recent' || value.relationshipSort === 'last_contact_asc' ? value.relationshipSort : 'closest',
    operationHistory: value.operationHistory === true || (value.operationHistory === undefined && value.workspace === 'operations' &&
      !!(operationRunID(value.operationRunID) || operationStatus || operationLane || operationKind || operationState || operationStartedFrom || operationStartedBefore)),
    operationLane,
    operationKind,
    operationState,
    operationStartedFrom,
    operationStartedBefore,
    operationRunID: operationRunID(value.operationRunID),
    operationStatus,
    settingsAuthority,
    settingsCategory: settingsCategory(value.workspace === 'operations' ? 'overview' : value.settingsCategory, settingsAuthority),
    timelineTab: value.timelineTab === 'person' || value.timelineTab === 'around' ? value.timelineTab : 'day',
    timelineDate: directoryDay(value.timelineDate),
    timelineWith: timelineReference(value.timelineWith),
    timelineAround: timelineReference(value.timelineAround),
    columns: columns(value.columns),
    columnWidths: widths(value.columnWidths),
    activeRow:
      typeof value.activeRow === 'string' || value.activeRow === null
        ? value.activeRow
        : null,
    selectedRow: selectedRow(value.selectedRow),
    inspectorPinned: true,
    conversationAnchor:
      typeof value.conversationAnchor === 'string' || value.conversationAnchor === null
        ? value.conversationAnchor
        : null,
    conversationTitleAnchor: typeof value.conversationTitleAnchor === 'string' ? value.conversationTitleAnchor : null,
    scrollAnchor: scrollAnchor(value.scrollAnchor)
  } as ExploreURLState;
}

// Fields that only describe one workspace stay out of the link when another
// workspace is shared; browser history still carries them for Back/Forward.
const WORKSPACE_FIELDS: Partial<Record<keyof ExploreURLState, ReadonlyArray<ExploreWorkspace>>> = {
  directoryQuery: ['relationships'],
  directoryContactState: ['relationships'],
  directoryCategory: ['relationships'],
  directoryOrganization: ['relationships'],
  directoryPrimaryChannel: ['relationships'],
  directoryLastContactAfter: ['relationships'],
  directoryLastContactBefore: ['relationships'],
  directorySort: ['relationships'],
  directoryPersonID: ['relationships'],
  peopleDuplicates: ['relationships'],
  identityState: ['relationships'],
  fileSort: ['files'],
  fileFilenameQuery: ['files'],
  fileMIMEFamilies: ['files'],
  personFilePresentation: ['relationships'],
  personFileDirections: ['relationships'],
  identityQuery: ['relationships'],
  identitySort: ['relationships'],
  analysisTarget: ['relationships'],
  selectedIdentifier: ['relationships'],
  relationshipFacet: ['relationships'],
  relationshipTarget: ['relationships'],
  relationshipShowAll: ['relationships'],
  relationshipCadence: ['relationships'],
  relationshipDueWithinDays: ['relationships'],
  relationshipFiles: ['relationships'],
  relationshipSaved: ['relationships'],
  relationshipSort: ['relationships'],
  settingsAuthority: ['settings'],
  settingsCategory: ['settings'],
  timelineTab: ['timeline'],
  timelineDate: ['timeline'],
  timelineWith: ['timeline'],
  timelineAround: ['timeline']
};
// Keyboard focus and scroll position live only in browser history.
const SESSION_ONLY_FIELDS = new Set<keyof ExploreURLState>(['activeRow', 'scrollAnchor']);

function sharedDetails(state: ExploreURLState): Record<string, unknown> {
  return Object.fromEntries(Object.entries(state).filter(([key, value]) => {
    const field = key as keyof ExploreURLState;
    if (field === 'schemaVersion' || field === 'workspace' || field === 'searchMode') return false;
    if (SESSION_ONLY_FIELDS.has(field)) return false;
    // The Files workspace implies its presentation, so a Files link need not repeat it.
    if (field === 'presentation' && state.workspace === 'files') return false;
    const owners = WORKSPACE_FIELDS[field];
    if (owners && !owners.includes(state.workspace)) return false;
    return JSON.stringify(value) !== JSON.stringify(defaultExploreURLState[field]);
  }));
}

export function serializeExploreURLState(state: ExploreURLState, baseSearch = ''): string {
  const parameters = new URLSearchParams(baseSearch.startsWith('?') ? baseSearch.slice(1) : baseSearch);
  const normalized = normalize(state);
  parameters.set('workspace', normalized.workspace);
  // An explicit mode keeps a shared link independent of browser preferences.
  parameters.set('mode', normalized.searchMode);
  const details = sharedDetails(normalized);
  if (Object.keys(details).length === 0) parameters.delete(STATE_PARAMETER);
  else parameters.set(STATE_PARAMETER, JSON.stringify({ schemaVersion: normalized.schemaVersion, ...details }));
  return `?${parameters.toString()}`;
}

function historyEntry(search: string, state: ExploreURLState, index: number): { exploreSearch: string; exploreState: unknown; exploreIndex: number } {
  // History entries must be structured-cloneable, so strip reactive proxies.
  return { exploreSearch: search, exploreState: JSON.parse(JSON.stringify(state)), exploreIndex: index };
}

export function parseExploreURLState(search: string): ExploreURLState {
  const parameters = new URLSearchParams(search.startsWith('?') ? search.slice(1) : search);
  const encoded = parameters.get(STATE_PARAMETER);
  let details: unknown = {};
  try {
    if (encoded !== null) details = JSON.parse(encoded);
  } catch {
    // A malformed detail payload must not discard the selected workspace.
  }
  return normalize({
    ...(isRecord(details) ? details : {}),
    ...(parameters.has('workspace') ? { workspace: parameters.get('workspace') } : {}),
    ...(parameters.has('mode') ? { searchMode: parameters.get('mode') } : {}),
  });
}

// A /messages/N link opens message N, whether the page loads at it or a host
// app that embeds the page calls pushState to it and then dispatches popstate.
export function rewriteMessagePath(browser: Pick<ExploreWindow, 'location' | 'history'>): void {
  const messageID = Number(/^\/messages\/([1-9]\d*)\/?$/.exec(browser.location.pathname)?.[1]);
  if (!messageID) return;
  const search = new URLSearchParams(serializeExploreURLState({
    ...defaultExploreURLState,
    selectedRow: recordingSelection(messageID),
  }));
  search.delete('mode');
  browser.history.replaceState(browser.history.state, '', `/?${search}${browser.location.hash}`);
}

export class ExploreState {
  current = $state<ExploreURLState>(freshDefaults());
  restorationEpoch = $state(1);
  holdLeave?: (leave: () => void, stay?: () => void) => boolean;
  // Drops a held leave whenever another navigation or history move commits.
  cancelHeldLeave?: () => void;
  private readonly browser: ExploreWindow;
  private readonly detached: boolean;
  private configuredDefaultSearchMode: ExploreSearchMode | undefined;
  private searchByMeaningOff = false;
  private committed: ExploreURLState;
  private historyIndex: number;
  private restoringHeldLeave = false;
  private pendingHeldLeaveRestore?: () => void;
  private pendingRestorationEpoch = $state<number | undefined>(1);
  private pendingSearchPriorFocus?: Pick<ExploreURLState, 'activeRow' | 'scrollAnchor'>;
  private readonly handlePopState = (): void => {
    if (this.restoringHeldLeave) {
      this.restoringHeldLeave = false;
      if (this.current.operationHistory) this.clearOperationHistory();
      return;
    }
    const next = this.readURLState();
    const nextIndex = this.browser.history.state?.exploreIndex ?? this.historyIndex;
    if ((this.current.operationHistory || next.operationHistory) && (Object.keys(next) as Array<keyof ExploreURLState>).every(key =>
        OPERATION_HISTORY_FIELDS.has(key) || JSON.stringify(this.current[key]) === JSON.stringify(next[key]))) {
      this.current.operationHistory = next.operationHistory;
      this.current.operationLane = next.operationLane;
      this.current.operationKind = next.operationKind;
      this.current.operationState = next.operationState;
      this.current.operationStartedFrom = next.operationStartedFrom;
      this.current.operationStartedBefore = next.operationStartedBefore;
      this.current.operationRunID = next.operationRunID;
      this.current.operationStatus = next.operationStatus;
      this.historyIndex = nextIndex;
      this.committed = normalize(this.current);
      this.cancelHeldLeave?.();
      return;
    }
    const commit = () => this.commitPopped(next, nextIndex);
    if (this.current.workspace === 'settings' && next.workspace !== 'settings' && this.holdPop(nextIndex - this.historyIndex, commit)) return;
    commit();
  };

  // An entry from before exploreIndex existed gives no direction, so the
  // browser stays on it while held: leaving commits it, staying pushes Settings back.
  private holdPop(delta: number, commit: () => void): boolean {
    if (delta === 0) {
      this.pendingHeldLeaveRestore = () => this.pushCommitted();
      const held = this.holdLeave?.(commit, this.pendingHeldLeaveRestore) ?? false;
      if (held && this.current.operationHistory) this.clearOperationHistory(false);
      return held;
    }
    if (!this.holdLeave?.(() => this.browser.history.go(delta))) return false;
    this.restoringHeldLeave = true;
    this.browser.history.go(-delta);
    return true;
  }

  private commitPopped(next: ExploreURLState, index: number): void {
    this.cancelHeldLeave?.();
    this.pendingHeldLeaveRestore = undefined;
    this.historyIndex = index;
    this.current = next;
    this.committed = normalize(this.current);
    this.pendingSearchPriorFocus = undefined;
    this.restorationEpoch += 1;
    this.pendingRestorationEpoch = this.restorationEpoch;
  }

  private pushCommitted(): void {
    this.pendingHeldLeaveRestore = undefined;
    const search = serializeExploreURLState(this.committed);
    const { pathname, hash } = this.browser.location;
    this.browser.history.pushState(historyEntry(search, this.committed, this.historyIndex), '', `${pathname}${search}${hash}`);
  }

  constructor(browser: ExploreWindow | null = window) {
    this.detached = browser === null;
    if (browser === null) {
      this.browser = window;
      this.historyIndex = 0;
      this.committed = normalize(this.current);
      return;
    }
    this.browser = browser;
    this.historyIndex = browser.history.state?.exploreIndex ?? 0;
    browser.history.replaceState({ ...browser.history.state, exploreIndex: this.historyIndex }, '', browser.location.href);
    this.current = this.readURLState();
    this.committed = normalize(this.current);
    this.rewriteLegacyFilesURL();
    browser.addEventListener('popstate', this.handlePopState);
  }

  // An Everything-as-Files link normalizes to the Files workspace; show that in
  // the address bar without adding a history entry.
  private rewriteLegacyFilesURL(): void {
    const { location, history } = this.browser;
    if (this.current.workspace !== 'files' || new URLSearchParams(location.search).get('workspace') === 'files') return;
    let search = serializeExploreURLState(this.current, location.search);
    // Keep a mode-less link mode-less so the daemon's configured default still applies.
    if (explicitSearchModeFromURL(location.search) === undefined) {
      const parameters = new URLSearchParams(search);
      parameters.delete('mode');
      search = parameters.size > 0 ? `?${parameters.toString()}` : '';
    }
    history.replaceState(
      {
        ...(isRecord(history.state) ? history.state : {}),
        ...historyEntry(search, this.current, this.historyIndex)
      },
      '',
      `${location.pathname}${search}${location.hash}`
    );
  }

  // The daemon-configured web.default_search_mode arrives asynchronously
  // (the settings fetch completes after this state is constructed), so it is
  // applied here rather than in the constructor. Re-resolving against the
  // live URL and saved preference keeps the precedence intact: an explicit
  // URL mode or a saved browser preference — including one written by an
  // in-session mode change, whose navigation also stamped the mode into the
  // URL — still wins over the configured default.
  setConfiguredDefaultSearchMode(mode: ExploreSearchMode | undefined): void {
    this.configuredDefaultSearchMode = mode;
    this.applySearchMode();
  }

  // The mode this browser remembers, or else the configured default.
  savedSearchMode(): ExploreSearchMode {
    return resolveInitialSearchMode(undefined, this.configuredDefaultSearchMode);
  }

  // While search by meaning is off, a saved Semantic or Hybrid mode searches by
  // words and stays saved, so it returns once search is on again.
  setSearchByMeaningOff(off: boolean): void {
    if (off === this.searchByMeaningOff) return;
    this.searchByMeaningOff = off;
    const saved = this.savedSearchMode();
    if (off) this.applySearchMode();
    else if (this.current.searchMode === 'full_text' && searchesByMeaning(saved)) {
      this.replaceCommittedNavigation({ searchMode: saved });
    }
  }

  private applySearchMode(): void {
    const resolved = this.resolveSearchMode();
    if (resolved === this.current.searchMode) return;
    this.current.searchMode = resolved;
    this.committed = normalize({ ...this.committed, searchMode: resolved });
  }

  // A mode named in the URL always applies.
  private resolveSearchMode(): ExploreSearchMode {
    const explicit = explicitSearchModeFromURL(this.browser.location.search);
    const mode = resolveInitialSearchMode(explicit, this.configuredDefaultSearchMode);
    return !explicit && this.searchByMeaningOff && searchesByMeaning(mode) ? 'full_text' : mode;
  }

  private rememberSearch(mode: ExploreSearchMode): void {
    if (this.detached) return;
    // Full text is all that works while search is off, so it is no choice to remember.
    if (this.searchByMeaningOff && mode === 'full_text' && searchesByMeaning(this.savedSearchMode())) return;
    rememberSearchMode(mode);
  }

  replaceTransient(patch: Partial<ExploreURLState>): void {
    this.navigate(patch, 'replace');
  }

  replaceCommittedNavigation(patch: Partial<ExploreURLState>): void {
    this.navigate(patch, 'replace');
    this.committed = normalize(this.current);
    this.pendingSearchPriorFocus = undefined;
  }

  replaceCommittedDraft(patch: Partial<ExploreURLState>): void {
    const priorCommitted = this.committed;
    this.navigate(patch, 'replace');
    this.committed = normalize({ ...priorCommitted, ...patch });
  }

  peekRestorationEpoch(): number | undefined {
    return this.pendingRestorationEpoch;
  }

  acknowledgeRestoration(epoch: number): void {
    if (this.pendingRestorationEpoch === epoch) this.pendingRestorationEpoch = undefined;
  }

  replaceSearchDraft(query: string, searchMode: ExploreSearchMode): void {
    this.rememberSearch(searchMode);
    this.pendingSearchPriorFocus ??= {
      activeRow: this.current.activeRow,
      scrollAnchor: this.current.scrollAnchor
        ? { ...this.current.scrollAnchor }
        : null
    };
    this.navigate({ query, searchMode, activeRow: null, scrollAnchor: null }, 'replace');
  }

  commitSearch(query: string, searchMode: ExploreSearchMode): void {
    this.rememberSearch(searchMode);
    this.navigate({ query, searchMode, selectedRow: null, conversationAnchor: null, activeRow: null, scrollAnchor: null }, 'push');
  }

  commitWorkspace(workspace: ExploreWorkspace): void {
    this.navigate({
      workspace,
      // The Relationships ranking and cluster-timeline endpoints accept no
      // text query (ranking is over reciprocity signals, not lexical), so a
      // carried search query could only ever half-apply (domains and files
      // yes, ranked people and cluster timeline no). Entering the hub drops
      // the carried query — visibly, in the URL state — so every surface
      // consistently reflects no text filter.
      ...(workspace === 'relationships' ? { query: '', peopleDuplicates: false } : {}),
      analysisTarget: null,
      selectedIdentifier: null,
      activeRow: null,
      selectedRow: null,
      conversationAnchor: null,
      scrollAnchor: null,
      operationStatus: '',
      settingsAuthority: ''
    }, 'push');
  }

  commitSearchIn(workspace: ExploreWorkspace, query: string, searchMode: ExploreSearchMode): void {
    this.rememberSearch(searchMode);
    this.navigate({
      workspace,
      query,
      searchMode,
      analysisTarget: null,
      selectedIdentifier: null,
      activeRow: null,
      selectedRow: null,
      conversationAnchor: null,
      scrollAnchor: null,
      operationStatus: '',
      settingsAuthority: ''
    }, 'push');
  }

  openOperationHistory(state: Partial<ExploreURLState>): void {
    const opening = !this.current.operationHistory;
    if (opening) {
      this.committed = normalize(this.current);
      this.pendingSearchPriorFocus = undefined;
    }
    this.navigate({ ...state, operationHistory: true }, 'push');
    if (opening) this.browser.history.replaceState({ ...this.browser.history.state, operationHistoryDepth: 1 }, '');
  }

  closeOperationHistory(): void {
    const depth = this.operationHistoryDepth();
    if (depth) this.browser.history.go(-depth);
    else this.clearOperationHistory();
  }

  // A held departure keeps Settings current but must not leave Past runs over its confirmation.
  // Replace in place: history.go would fire popstate and re-enter the held departure.
  private clearHeldOperationHistory(patch: Partial<ExploreURLState>): void {
    if (patch.operationHistory === false && this.current.operationHistory) this.clearOperationHistory();
  }

  private clearOperationHistory(replaceURL = true): void {
    const patch: Partial<ExploreURLState> = { operationHistory: false, operationLane: '', operationKind: '',
      operationState: '', operationStartedFrom: '', operationStartedBefore: '', operationRunID: null, operationStatus: '' };
    Object.assign(this.current, patch);
    this.committed = normalize(this.current);
    if (replaceURL) {
      // Closing the overlay preserves the Settings leave choice already being held.
      this.pendingSearchPriorFocus = undefined;
      const search = serializeExploreURLState(this.current, this.browser.location.search);
      const { pathname, hash } = this.browser.location;
      this.browser.history.replaceState(historyEntry(search, this.current, this.historyIndex), '', `${pathname}${search}${hash}`);
    }
  }

  commitNavigation(patch: Partial<ExploreURLState>): void {
    const selectionChanged = 'selectedRow' in patch && patch.selectedRow !== this.current.selectedRow;
    this.navigate(selectionChanged && !('conversationAnchor' in patch)
      ? { ...patch, conversationAnchor: null }
      : patch, 'push');
  }

  commitRestorableNavigation(patch: Partial<ExploreURLState>): void {
    this.navigate(patch, 'push');
    this.restorationEpoch += 1;
    this.pendingRestorationEpoch = this.restorationEpoch;
  }

  replaceCommittedRestorableNavigation(patch: Partial<ExploreURLState>): void {
    this.navigate(patch, 'replace');
    this.committed = normalize(this.current);
    this.pendingSearchPriorFocus = undefined;
    this.restorationEpoch += 1;
    this.pendingRestorationEpoch = this.restorationEpoch;
  }

  commitGrouping(dimension: ExploreGroupDimension): void {
    if (!isGroupingDimension(dimension) || this.current.groupingChain.includes(dimension)) return;
    this.navigate({
      groupingChain: [...this.current.groupingChain, dimension],
      activeRow: null,
      scrollAnchor: null
    }, 'push');
  }

  commitUngroup(): void {
    if (this.current.groupingChain.length === 0) return;
    this.navigate({
      groupingChain: this.current.groupingChain.slice(0, -1),
      activeRow: null,
      scrollAnchor: null
    }, 'push');
  }

  predicate(): ExplorePredicate {
    const query = this.current.query.trim();
    return {
      ...(query ? { query, search_mode: this.current.searchMode } : {}),
      filters: this.current.filters,
      grouping: this.current.groupingChain,
      presentation: this.current.presentation,
      sort: requestSort(this.current),
      limit: 500
    };
  }

  destroy(): void {
    if (!this.detached) this.browser.removeEventListener('popstate', this.handlePopState);
  }

  private readURLState(): ExploreURLState {
    rewriteMessagePath(this.browser);
    const history = this.browser.history.state;
    const parsed = isRecord(history) && history.exploreSearch === this.browser.location.search &&
      isRecord(history.exploreState)
      ? normalize(history.exploreState)
      : parseExploreURLState(this.browser.location.search);
    parsed.searchMode = this.resolveSearchMode();
    return parsed;
  }

  holdNavigation(patch: Partial<ExploreURLState>, leave: () => void): boolean {
    this.pendingHeldLeaveRestore?.();
    this.cancelHeldLeave?.();
    const held = this.current.workspace === 'settings' && patch.workspace !== undefined && patch.workspace !== 'settings' &&
      (this.holdLeave?.(leave) ?? false);
    if (held) this.clearHeldOperationHistory(patch);
    return held;
  }

  private navigate(
    patch: Partial<ExploreURLState>,
    mode: 'push' | 'replace'
  ): void {
    if (this.holdNavigation(patch, () => this.navigate(patch, mode))) return;
    let effectivePatch = patch;
    if ('selectedRow' in patch && patch.selectedRow !== this.current.selectedRow && !('conversationTitleAnchor' in patch)) {
      effectivePatch = { ...effectivePatch, conversationTitleAnchor: null };
    }
    // Files owns the 'files' presentation, so leaving it must not carry it into Everything.
    if (this.current.workspace === 'files' && patch.workspace !== undefined &&
      patch.workspace !== 'files' && !('presentation' in patch)) {
      effectivePatch = { ...effectivePatch, presentation: defaultExploreURLState.presentation };
    }
    if (!('operationRunID' in patch) && OPERATION_FILTER_FIELDS.some((key) =>
      key in patch && normalize({ ...this.current, ...patch })[key] !== this.current[key])) {
      effectivePatch = { ...effectivePatch, operationRunID: null };
    }
    const patchKeys = Object.keys(effectivePatch);
    if (patchKeys.some((key) => !OPERATION_HISTORY_FIELDS.has(key) &&
      (mode === 'push' || RESTORATION_INVALIDATING_FIELDS.has(key)))) {
      this.pendingRestorationEpoch = undefined;
    }
    const baseSearch = this.detached ? '' : this.browser.location.search;
    if (mode === 'push' && !this.detached) {
      const priorFocus = this.pendingSearchPriorFocus;
      const transient = Object.fromEntries(
        TRANSIENT_HISTORY_FIELDS
          .filter((key) => !priorFocus || (key !== 'activeRow' && key !== 'scrollAnchor'))
          .map((key) => [key, this.current[key]])
      ) as Partial<ExploreURLState>;
      const priorEntry = normalize({ ...this.committed, ...transient, ...priorFocus });
      const priorSearch = serializeExploreURLState(priorEntry, baseSearch);
      const committedURL = `${this.browser.location.pathname}${priorSearch}${this.browser.location.hash}`;
      this.browser.history.replaceState({ ...historyEntry(priorSearch, priorEntry, this.historyIndex), ...this.archiveHistoryState(priorEntry.selectedRow), ...this.operationHistoryState(priorEntry), ...this.relationshipReaderHistoryState(priorEntry) }, '', committedURL);
    }
    const next = normalize({ ...this.current, ...effectivePatch });
    // Preserve per-field reactivity: transient scroll/column changes must not
    // invalidate consumers that only read the canonical server predicate.
    const keysToApply = OPERATION_FILTER_FIELDS.some((key) => key in effectivePatch)
      ? [...new Set([...patchKeys, ...OPERATION_FILTER_FIELDS, 'operationRunID'])]
      : patchKeys;
    // Workspace and presentation normalize together (Files owns the 'files' presentation).
    if (patchKeys.includes('workspace') || patchKeys.includes('presentation')) {
      keysToApply.push('workspace', 'presentation');
    }
    for (const key of keysToApply) {
      if (key in next) this.current[key] = next[key];
    }
    if (this.detached) {
      this.committed = normalize(this.current);
      return;
    }
    const search = serializeExploreURLState(this.current, baseSearch);
    const url = `${this.browser.location.pathname}${search}${this.browser.location.hash}`;
    if (mode === 'push') this.historyIndex += 1;
    const history = historyEntry(search, this.current, this.historyIndex);
    if (mode === 'push') {
      this.browser.history.pushState({ ...history, ...this.operationHistoryState(next, 1), ...this.relationshipReaderHistoryState(next) }, '', url);
      this.committed = normalize(this.current);
      this.pendingSearchPriorFocus = undefined;
    } else this.browser.history.replaceState({ ...history, ...this.archiveHistoryState(this.current.selectedRow), ...this.operationHistoryState(this.current), ...this.relationshipReaderHistoryState(this.current) }, '', url);
  }

  private relationshipReaderHistoryState(state: ExploreURLState): Record<string, unknown> | null {
    return relationshipHistoryState(this.browser.history.state, state.workspace, state.relationshipTarget);
  }

  private operationHistoryDepth(): number {
    const depth = this.browser.history.state?.operationHistoryDepth;
    return Number.isSafeInteger(depth) && depth > 0 ? depth : 0;
  }

  private operationHistoryState(state: ExploreURLState, step = 0): { operationHistoryDepth: number } | null {
    const depth = this.operationHistoryDepth();
    return state.operationHistory && depth ? { operationHistoryDepth: depth + step } : null;
  }

  private archiveHistoryState(selectedRow: string | null): { [ARCHIVE_MEETING_HISTORY_KEY]: ArchiveMeetingHistory } | null {
    const marker = parseArchiveMeetingHistory(this.browser.history.state, selectedRow);
    return marker ? { [ARCHIVE_MEETING_HISTORY_KEY]: marker } : null;
  }
}

export class ExploreSelectionState {
  mode = $state<'explicit' | 'all_matching'>('explicit');
  readonly explicitKeys = new SvelteSet<string>();
  readonly exclusions = new SvelteSet<string>();
  private allMatching?: Omit<AllMatchingExploreSelection, 'exclusions'>;
  private rangeAnchorKey: string | undefined;

  get count(): number {
    return this.mode === 'explicit' ? this.explicitKeys.size : 0;
  }

  isSelected(key: string): boolean {
    return this.mode === 'explicit' ? this.explicitKeys.has(key) : !this.exclusions.has(key);
  }

  selectedKeys(keys: string[]): string[] {
    return keys.filter((key) => this.isSelected(key));
  }

  toggle(key: string, index: number, orderedKeys: string[], range = false): void {
    if (this.mode === 'all_matching') {
      if (this.exclusions.has(key)) this.exclusions.delete(key);
      else this.exclusions.add(key);
      return;
    }
    const rangeAnchor = this.rangeAnchorKey ? orderedKeys.indexOf(this.rangeAnchorKey) : -1;
    if (range && rangeAnchor >= 0) {
      const start = Math.min(rangeAnchor, index);
      const end = Math.max(rangeAnchor, index);
      for (let cursor = start; cursor <= end; cursor += 1) {
        const next = orderedKeys[cursor];
        if (next !== undefined) this.explicitKeys.add(next);
      }
      return;
    }
    if (this.explicitKeys.has(key)) this.explicitKeys.delete(key);
    else this.explicitKeys.add(key);
    this.rangeAnchorKey = key;
  }

  selectVisible(keys: string[]): void {
    if (this.mode === 'all_matching') {
      for (const key of keys) this.exclusions.delete(key);
      return;
    }
    for (const key of keys) this.explicitKeys.add(key);
    if (keys.length > 0) this.rangeAnchorKey = keys[0];
  }

  selectAllMatching(selection: AllMatchingExploreSelection): void {
    if (selection.predicateFingerprint !== predicateFingerprint(selection.predicate)) {
      throw new Error('All-matching selection predicate fingerprint does not match');
    }
    if (selection.resultGeneration < 1) {
      throw new Error('All-matching selection requires a result generation');
    }
    if (
      (selection.predicate.search_mode === 'semantic' ||
        selection.predicate.search_mode === 'hybrid') &&
      !selection.candidateSnapshotId
    ) {
      throw new Error('Semantic all-matching selection requires a server candidate snapshot');
    }
    if (!hasValidSearchAuthority(
      selection.predicate,
      selection.searchProvenance,
      selection.candidateSnapshotId
    )) {
      throw new Error('All-matching selection search provenance does not match its mode');
    }
    this.clear();
    this.mode = 'all_matching';
    const { exclusions, ...pinned } = selection;
    this.allMatching = pinned;
    for (const key of exclusions) this.exclusions.add(key);
  }

  clear(): void {
    this.mode = 'explicit';
    this.explicitKeys.clear();
    this.exclusions.clear();
    this.allMatching = undefined;
    this.rangeAnchorKey = undefined;
  }

  snapshot(): ExploreSelection {
    if (this.mode === 'all_matching' && this.allMatching) {
      return { ...this.allMatching, exclusions: [...this.exclusions] };
    }
    return { mode: 'explicit', rowKeys: [...this.explicitKeys] };
  }
}

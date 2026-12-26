import type { SelectDropdownOption } from '@kenn-io/kit-ui';

import type { ExploreGroupDimension } from '../explore/models';

export type GroupingConcept =
  | 'people'
  | 'identifiers'
  | 'domains'
  | 'time'
  | 'source'
  | 'modality'
  | 'kind'
  | 'mailing_lists'
  | 'labels'
  | 'attachment_facts'
  | 'conversation';

export interface GroupingCatalogEntry {
  concept: GroupingConcept;
  label: string;
  keywords: string;
  requestable: boolean;
  drillable: boolean;
  requestDimensions: readonly ExploreGroupDimension[];
}

/**
 * One product-level grouping catalog for controls, commands, URL validation,
 * and Saved Views. Unsupported concepts stay visible and explicit, but have no
 * request dimension and therefore can never leak an invalid API value.
 */
export const GROUPING_CATALOG: readonly GroupingCatalogEntry[] = [
  {
    concept: 'people',
    label: 'People',
    keywords: 'person sender recipient email phone identity',
    requestable: true,
    drillable: true,
    requestDimensions: ['participant']
  },
  {
    concept: 'identifiers',
    label: 'Identifiers',
    keywords: 'email phone address account identity',
    requestable: false,
    drillable: false,
    requestDimensions: []
  },
  {
    concept: 'domains',
    label: 'Domains',
    keywords: 'organization host email domain',
    requestable: true,
    drillable: true,
    requestDimensions: ['domain']
  },
  {
    concept: 'time',
    label: 'Time',
    keywords: 'year month date annual monthly',
    requestable: true,
    drillable: true,
    requestDimensions: ['year', 'month']
  },
  {
    concept: 'source',
    label: 'Source',
    keywords: 'account archive provider',
    requestable: true,
    drillable: true,
    requestDimensions: ['source']
  },
  {
    concept: 'modality',
    label: 'Modality',
    keywords: 'type email chat text calendar meeting note',
    requestable: true,
    drillable: true,
    requestDimensions: ['message_type']
  },
  {
    concept: 'kind',
    label: 'Entry kind',
    keywords: 'entry kind message conversation',
    requestable: true,
    drillable: true,
    requestDimensions: ['kind']
  },
  {
    concept: 'mailing_lists',
    label: 'Lists',
    keywords: 'mailing list newsletter list id list-id',
    requestable: true,
    drillable: true,
    requestDimensions: ['mailing_list']
  },
  {
    concept: 'labels',
    label: 'Labels',
    keywords: 'tag category mailbox',
    requestable: false,
    drillable: false,
    requestDimensions: []
  },
  {
    concept: 'attachment_facts',
    label: 'Attachment facts',
    keywords: 'file attachment size type extension',
    requestable: false,
    drillable: false,
    requestDimensions: []
  },
  {
    concept: 'conversation',
    label: 'Conversation',
    keywords: 'thread chat logical entry',
    requestable: false,
    drillable: false,
    requestDimensions: []
  }
] as const;

const requestableDimensions = new Set<ExploreGroupDimension>(
  GROUPING_CATALOG.flatMap((entry) => entry.requestDimensions)
);

export function isGroupingDimension(value: unknown): value is ExploreGroupDimension {
  return typeof value === 'string' && requestableDimensions.has(value as ExploreGroupDimension);
}

export function validateGroupingChain(value: unknown): ExploreGroupDimension[] {
  return Array.isArray(value) && value.every(isGroupingDimension)
    ? [...value]
    : [];
}

export function groupingByDimension(
  dimension: ExploreGroupDimension
): GroupingCatalogEntry {
  return GROUPING_CATALOG.find((entry) => entry.requestDimensions.includes(dimension))!;
}

export function groupingDimensionLabel(dimension: ExploreGroupDimension): string {
  const entry = groupingByDimension(dimension);
  if (entry.concept !== 'time') return entry.label;
  return dimension === 'year' ? 'Year' : 'Month';
}

export function groupingOptions(
  options: {
    excluded?: readonly ExploreGroupDimension[];
    includeUnavailable?: boolean;
  } = {}
): SelectDropdownOption[] {
  const excluded = new Set(options.excluded ?? []);
  const result: SelectDropdownOption[] = [];
  for (const entry of GROUPING_CATALOG) {
    for (const dimension of entry.requestDimensions) {
      if (!excluded.has(dimension)) {
        result.push({ value: dimension, label: groupingDimensionLabel(dimension) });
      }
    }
    if (options.includeUnavailable && !entry.requestable) {
      result.push({
        value: `unavailable:${entry.concept}`,
        label: `${entry.label} (not available yet)`,
        disabled: true
      });
    }
  }
  return result;
}

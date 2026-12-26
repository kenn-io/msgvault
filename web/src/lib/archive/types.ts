import type { MessageReaction } from '../api/generated/models';

export type ArchiveSearchMode = 'fts' | 'vector' | 'hybrid';

export type ArchiveFilterValue = string | number | boolean | string[];

export interface ArchiveFilter {
  field: string;
  operator: string;
  value: ArchiveFilterValue;
}

export interface ArchiveSort {
  field: string;
  direction: 'asc' | 'desc';
}

export type ArchivePresentation = 'table' | 'timeline' | 'files' | 'conversations';

/**
 * Browser-restorable analytical context. Bulk selection is deliberately
 * excluded: selection can be large and is scoped to one live archive revision.
 */
export interface ArchiveURLState {
  schemaVersion: number;
  query: string;
  searchMode: ArchiveSearchMode;
  filters: ArchiveFilter[];
  groupingChain: string[];
  presentation: ArchivePresentation;
  sort: ArchiveSort[];
  columns: string[];
  selectedRow: string | null;
  inspectorPinned: boolean;
  conversationAnchor: string | null;
  scrollKey: string | null;
  bulkSelection?: never;
  [futureField: string]: unknown;
}

export interface ArchiveMessageSummary {
  id: number;
  conversationId: number;
  subject: string;
  sender: string;
  recipients: string[];
  sentAt: string;
  allDayDate?: string;
  snippet: string;
}

export interface ArchiveAttachment {
  id: number;
  /** The bytes are stored and downloadable. */
  stored?: boolean;
  filename: string;
  mimeType: string;
  sizeBytes: number;
}

export interface ArchiveMessageDetail extends ArchiveMessageSummary {
  senderParticipantID?: number;
  recipientParticipants?: { display: string; participantID: number }[];
  messageType?: string;
  replyToMessageId?: number;
  sourceMessageId?: string;
  reactions?: MessageReaction[];
  relatedMessageId?: number;
  /** The archive owner sent this message. */
  fromMe?: boolean;
  /** The owner's participant, set on messages the owner sent. */
  ownerParticipantID?: number;
  /** The message was not sent. */
  isDraft?: boolean;
  /** The source no longer has the message; the archive keeps it. */
  deletedFromSource?: boolean;
  /** The conversation window sent only a snippet; the body loads on demand. */
  bodyOmitted?: boolean;
  linkedMessageIds?: number[];
  body: string;
  bodyHtml?: string;
  attachments: ArchiveAttachment[];
}

export type MessageViewMode = 'html' | 'text';

import type { MessageReaction } from '../api/generated/models';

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

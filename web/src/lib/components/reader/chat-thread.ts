import LinkifyIt from 'linkify-it';

import type { ArchiveMessageDetail } from '../../archive/types';
import { browserTimeZone, dayHeading, localDate } from '../../timeline/format';

// Bubbles suit apps that put your messages on the right; Explore's CHAT_MESSAGE_TYPES also includes left-aligned rooms.
export const CHAT_BUBBLE_TYPES = new Set([
  'whatsapp', 'imessage', 'sms', 'mms', 'rcs', 'signal', 'telegram', 'google_voice_text', 'google_chat',
  'beeper', 'fbmessenger', 'facebook_messages', 'instagram', 'instagram_messages', 'line', 'x_dm', 'chatwoot',
]);

/** The identity a sender is grouped by: the participant when known, else the sender text. */
export function senderKey(message: Pick<ArchiveMessageDetail, 'sender' | 'senderParticipantID'>): string {
  return message.senderParticipantID === undefined ? `name:${message.sender}` : `participant:${message.senderParticipantID}`;
}

export function hasHTMLBody(message: Pick<ArchiveMessageDetail, 'bodyHtml'>): boolean {
  return typeof message.bodyHtml === 'string' && message.bodyHtml.trim() !== '';
}

export interface ChatRun<T> {
  fromMe: boolean;
  messages: T[];
}

export interface ChatDay<T> {
  key: string;
  label: string;
  runs: ChatRun<T>[];
}

/** Splits a chat into local days, and each day into runs of one sender. */
export function chatRuns<T extends Pick<ArchiveMessageDetail, 'sentAt' | 'sender' | 'senderParticipantID' | 'fromMe'>>(
  messages: T[],
): ChatDay<T>[] {
  const days: ChatDay<T>[] = [];
  let previous: T | undefined;
  const timezone = browserTimeZone();
  for (const message of messages) {
    const key = localDate(message.sentAt, timezone);
    let day = days[days.length - 1];
    if (!day || day.key !== key) {
      day = { key, label: dayHeading(key), runs: [] };
      days.push(day);
      previous = undefined;
    }
    const fromMe = Boolean(message.fromMe);
    const run = day.runs[day.runs.length - 1];
    const sameRun = run && previous && Boolean(previous.fromMe) === fromMe && senderKey(previous) === senderKey(message);
    if (sameRun) run.messages.push(message);
    else day.runs.push({ fromMe, messages: [message] });
    previous = message;
  }
  return days;
}

export interface TextPart {
  text: string;
  href?: string;
}

const finder = new LinkifyIt({ fuzzyLink: false, fuzzyEmail: false, fuzzyIP: false });

/** Splits plain text into text and http(s) links. */
export function linkify(text: string): TextPart[] {
  const parts: TextPart[] = [];
  let last = 0;
  for (const match of finder.match(text) ?? []) {
    if (!/^https?:\/\//i.test(match.raw)) continue;
    if (match.index > last) parts.push({ text: text.slice(last, match.index) });
    parts.push({ text: match.raw, href: match.url });
    last = match.lastIndex;
  }
  if (last < text.length) parts.push({ text: text.slice(last) });
  return parts;
}

/** iMessage marks each attachment's place in the text with U+FFFC; all text is otherwise shown as written. */
export function bubbleText(raw: string, message: Pick<ArchiveMessageDetail, 'messageType' | 'attachments'>): string {
  return (message.messageType === 'imessage' || message.messageType === 'rcs') && message.attachments.length > 0 ? raw.replace(/\ufffc/g, '') : raw;
}

/** Reactions with repeats counted, in the order first seen. */
export function reactionText(reactions: ArchiveMessageDetail['reactions'] = []): string {
  const counts = new Map<string, number>();
  for (const { value } of reactions) counts.set(value, (counts.get(value) ?? 0) + 1);
  return Array.from(counts, ([value, n]) => (n > 1 ? `${value} ×${n}` : value)).join(' ');
}

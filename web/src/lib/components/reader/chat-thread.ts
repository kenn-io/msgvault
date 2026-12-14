import type { ArchiveMessageDetail } from '../../archive/types';

/** The identity a sender is grouped by: the participant when known, else the sender text. */
export function senderKey(message: Pick<ArchiveMessageDetail, 'sender' | 'senderParticipantID'>): string {
  return message.senderParticipantID === undefined ? `name:${message.sender}` : `participant:${message.senderParticipantID}`;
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

/** A new run starts when the sender changes or after this long a pause. */
const runGapMs = 60 * 60 * 1000;

function dayKey(date: Date): string {
  return `${date.getFullYear()}-${date.getMonth() + 1}-${date.getDate()}`;
}

export function dayLabel(date: Date, now: Date = new Date()): string {
  const today = new Date(now.getFullYear(), now.getMonth(), now.getDate());
  const day = new Date(date.getFullYear(), date.getMonth(), date.getDate());
  const diff = Math.round((today.getTime() - day.getTime()) / 86_400_000);
  if (diff === 0) return 'Today';
  if (diff === 1) return 'Yesterday';
  if (diff > 1 && diff < 7) return date.toLocaleDateString([], { weekday: 'long' });
  return date.toLocaleDateString([], {
    weekday: 'short',
    day: 'numeric',
    month: 'long',
    ...(date.getFullYear() === now.getFullYear() ? {} : { year: 'numeric' }),
  });
}

/** Splits a chat into local days, and each day into runs of one sender. */
export function chatRuns<T extends Pick<ArchiveMessageDetail, 'sentAt' | 'sender' | 'senderParticipantID' | 'fromMe'>>(
  messages: T[],
  now: Date = new Date(),
): ChatDay<T>[] {
  const days: ChatDay<T>[] = [];
  let previous: T | undefined;
  for (const message of messages) {
    const at = new Date(message.sentAt);
    const key = dayKey(at);
    let day = days[days.length - 1];
    if (!day || day.key !== key) {
      day = { key, label: dayLabel(at, now), runs: [] };
      days.push(day);
      previous = undefined;
    }
    const fromMe = Boolean(message.fromMe);
    const run = day.runs[day.runs.length - 1];
    const sameRun = run && previous && Boolean(previous.fromMe) === fromMe && senderKey(previous) === senderKey(message) &&
      at.getTime() - new Date(previous.sentAt).getTime() < runGapMs;
    if (sameRun) run.messages.push(message);
    else day.runs.push({ fromMe, messages: [message] });
    previous = message;
  }
  return days;
}

const emojiOnly = /^(?:\p{Extended_Pictographic}|\p{Emoji_Component}|‍|️|\s){1,24}$/u;

/** One to three emoji with no other text show large, without a bubble. */
export function isEmojiOnly(text: string): boolean {
  const trimmed = text.trim();
  if (!trimmed || /^[\d#*\s]+$/.test(trimmed) || !emojiOnly.test(trimmed)) return false;
  return [...new Intl.Segmenter(undefined, { granularity: 'grapheme' }).segment(trimmed)].filter((s) => s.segment.trim()).length <= 3;
}

export interface TextPart {
  text: string;
  href?: string;
}

const urlPattern = /\bhttps?:\/\/[^\s<>"']+/g;

const openerFor: Record<string, string> = { ')': '(', ']': '[' };

/** Drops trailing punctuation, and a closing bracket the URL itself never opened. */
function trimUrl(url: string): string {
  for (;;) {
    const last = url.at(-1) ?? '';
    const opener = openerFor[last];
    const closing = opener ? url.split(last).length > url.split(opener).length : '.,;:!?'.includes(last);
    if (!closing) return url;
    url = url.slice(0, -1);
  }
}

/** Splits plain text into text and http(s) links. Trailing punctuation stays text. */
export function linkify(text: string): TextPart[] {
  const parts: TextPart[] = [];
  let last = 0;
  for (const match of text.matchAll(urlPattern)) {
    const url = trimUrl(match[0]);
    const start = match.index ?? 0;
    if (start > last) parts.push({ text: text.slice(last, start) });
    parts.push({ text: url, href: url });
    last = start + url.length;
  }
  if (last < text.length) parts.push({ text: text.slice(last) });
  return parts;
}

/** iMessage marks each attachment's place in the text with U+FFFC; the rest of the text, spaces included, is shown as written. */
export function bubbleText(raw: string): string {
  return raw.replace(/\ufffc/g, '');
}

/** Splits "Name <+33…>" or "Name <a@b>" into the name and the address. */
export function splitSender(sender: string): { name: string; address: string } {
  const match = /^\s*(.*?)\s*<([^<>]+)>\s*$/.exec(sender);
  if (!match || !match[1]) return { name: sender.trim(), address: match?.[2] ?? '' };
  return { name: match[1], address: match[2] };
}

/** The chat media kind for a MIME type, so attachments get the right tile and icon. */
export function mediaKind(mimeType: string): string | undefined {
  const type = mimeType.toLowerCase();
  if (type === 'image/gif') return 'gif';
  if (type.startsWith('image/')) return 'image';
  if (type.startsWith('video/')) return 'video';
  if (type.startsWith('audio/')) return 'audio';
  return type ? 'document' : undefined;
}

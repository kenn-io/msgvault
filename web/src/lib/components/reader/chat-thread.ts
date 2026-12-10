import type { ArchiveMessageDetail } from '../../archive/types';

/** Message types that read as a phone chat rather than as mail. */
const chatTypes = new Set(['whatsapp', 'imessage', 'sms', 'signal', 'telegram', 'matrix', 'beeper', 'google_chat']);

export function isChatMessageType(messageType: string | undefined): boolean {
  return chatTypes.has(messageType ?? '');
}

export type ChatStyle = 'whatsapp' | 'imessage' | 'sms' | 'chat';

/** Picks the bubble colours from the conversation's most common message type. */
export function chatStyle(messages: Pick<ArchiveMessageDetail, 'messageType'>[]): ChatStyle {
  const counts = new Map<string, number>();
  for (const message of messages) counts.set(message.messageType ?? '', (counts.get(message.messageType ?? '') ?? 0) + 1);
  const top = [...counts.entries()].sort((a, b) => b[1] - a[1])[0]?.[0];
  if (top === 'whatsapp' || top === 'imessage' || top === 'sms') return top;
  return 'chat';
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
export function chatRuns<T extends Pick<ArchiveMessageDetail, 'sentAt' | 'sender' | 'fromMe'>>(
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
    const sameRun = run && previous && Boolean(previous.fromMe) === fromMe && previous.sender === message.sender &&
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

/** Splits plain text into text and http(s) links. Trailing punctuation stays text. */
export function linkify(text: string): TextPart[] {
  const parts: TextPart[] = [];
  let last = 0;
  for (const match of text.matchAll(urlPattern)) {
    let url = match[0];
    const trail = /[.,;:!?)\]]+$/.exec(url)?.[0] ?? '';
    if (trail && !(trail.startsWith(')') && url.includes('('))) url = url.slice(0, -trail.length);
    const start = match.index ?? 0;
    if (start > last) parts.push({ text: text.slice(last, start) });
    parts.push({ text: url, href: url });
    last = start + url.length;
  }
  if (last < text.length) parts.push({ text: text.slice(last) });
  return parts;
}

/** A stable hue per sender name, for the name above group bubbles. */
export function senderHue(name: string): number {
  let hash = 0;
  for (const char of name) hash = (hash * 31 + (char.codePointAt(0) ?? 0)) >>> 0;
  return hash % 360;
}

export interface ChatBody {
  text: string;
  forwarded: boolean;
  /** Media kind named by a placeholder such as "[video]" when the message has no attachment row. */
  placeholder?: { mediaType: string; filename: string };
}

const placeholderPattern = /^\[(image|video|audio|gif|sticker|voice(?: note)?|file: ([^\]\n]*))\][ \t]*/i;
const forwardedPattern = /^[ \t]*[↷↱][ \t]*Forwarded[ \t]*$/m;

/**
 * Splits the text a chat bridge stores for a media message ("[video] caption",
 * "[file: a.pdf]", "↷ Forwarded") into the caption, a forwarded flag and, when
 * no attachment row backs it, the media kind the placeholder names.
 */
export function chatBody(raw: string, hasAttachments: boolean): ChatBody {
  // iMessage marks each attachment's place in the text with U+FFFC.
  let text = raw.replace(/\ufffc/g, '');
  let placeholder: ChatBody['placeholder'];
  const match = placeholderPattern.exec(text);
  if (match) {
    text = text.slice(match[0].length);
    if (!hasAttachments) {
      const kind = match[1].toLowerCase();
      placeholder = kind.startsWith('file:')
        ? { mediaType: 'document', filename: (match[2] ?? '').trim() }
        : { mediaType: kind.startsWith('voice') ? 'voice_note' : kind, filename: '' };
    }
  }
  const forwarded = forwardedPattern.test(text);
  if (forwarded) text = text.replace(forwardedPattern, '');
  return { text: text.trim(), forwarded, placeholder };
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

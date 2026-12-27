/**
 * Plain-text helpers that make a mail thread read like a conversation: the
 * new words of each reply apart from the quoted history and the signature,
 * and the time that passed between two messages.
 */

import { truncate } from '@kenn-io/kit-ui/utils/time';

export interface ReplyParts {
  /** What the sender wrote in this message. */
  fresh: string;
  /** The signature, quoted history and forwarded header, in their original order. */
  folded: string;
}

const ATTRIBUTION = /^(?:on|le|am|el|il|op|em)\b.{0,240}?(?:wrote|a écrit|schrieb|escribió|ha scritto|schreef|escreveu)\s*:\s*$/i;
const ORIGINAL_MESSAGE = /^-{2,}\s*(?:original message|message d'origine|ursprüngliche nachricht|forwarded message|message transféré|messaggio originale|mensaje original)\s*-{2,}\s*$/i;
const HEADER_FROM = /^\*?(?:from|de|von|da|van)\s*(?:\*\s*)?:/i;
const HEADER_FOLLOW = /^\*?(?:sent|date|envoyé|gesendet|inviato|enviado|to|à|an|subject|objet|betreff)\s*(?:\*\s*)?:/i;
const RULE = /^_{8,}\s*$/;
const SIGNATURE = /^-- $/;

function attributionAt(lines: string[], index: number): number {
  const line = lines[index]?.trim() ?? '';
  if (ATTRIBUTION.test(line)) return 1;
  const next = lines[index + 1]?.trim();
  return next !== undefined && ATTRIBUTION.test(`${line} ${next}`) ? 2 : 0;
}

function isHeaderBlock(lines: string[], index: number): boolean {
  if (!HEADER_FROM.test(lines[index]!.trim())) return false;
  for (let next = index + 1; next < Math.min(lines.length, index + 5); next++) {
    if (HEADER_FOLLOW.test(lines[next]!.trim())) return true;
  }
  return false;
}

function quoteBlockStart(lines: string[], end: number): number {
  let start = end;
  let hasQuote = false;
  while (start > 0) {
    const line = lines[start - 1]!.trim();
    if (line.startsWith('>')) hasQuote = true;
    else if (line !== '') break;
    start--;
  }
  if (!hasQuote) return end;
  if (start >= 2 && attributionAt(lines, start - 2) === 2) return start - 2;
  if (start >= 1 && attributionAt(lines, start - 1) === 1) return start - 1;
  return start;
}

/** The first line where the quoted part of a reply starts, or -1. */
function quoteStart(lines: string[]): number {
  const trailingQuote = quoteBlockStart(lines, lines.length);
  // Don't hide a reply or a new paragraph after a signature-like separator.
  let lastReply = trailingQuote - 1;
  while (lastReply >= 0) {
    const text = lines[lastReply]!.trim();
    if (text.startsWith('>') || attributionAt(lines, lastReply) > 0 || /^(?:p\.?s\.?\b)/i.test(text)) break;
    lastReply--;
  }
  for (let index = 0; index < lines.length; index++) {
    const line = lines[index]!.trim();
    if (index >= lastReply && SIGNATURE.test(lines[index]!.replace(/\r$/, ''))) return quoteBlockStart(lines, index);
    if (ORIGINAL_MESSAGE.test(line)) return index;
    if (RULE.test(line) && lines.slice(index + 1, index + 3).some((next) => HEADER_FROM.test(next.trim()))) return index;
    if (isHeaderBlock(lines, index)) return index;
    if (index === trailingQuote) return index;
  }
  return -1;
}

function replyParts(body: string, snippet = false): ReplyParts {
  const text = body.replace(/\r\n?/g, '\n');
  const trim = (value: string) => value.replace(/^(?:[ \t]*\n)+/, '').trimEnd();
  const lines = text.split('\n');
  const start = quoteStart(lines);
  if (start <= 0) {
    // A body that is nothing but a quote (or has no quote) keeps everything visible.
    return { fresh: snippet && start === 0 ? '' : trim(text), folded: '' };
  }
  const fresh = trim(lines.slice(0, start).join('\n'));
  const folded = trim(lines.slice(start).join('\n'));
  return fresh === '' ? { fresh: snippet ? '' : trim(text), folded: '' } : { fresh, folded };
}

/** Splits a plain-text mail body into the new words and what can fold away. */
export function splitReply(body: string): ReplyParts {
  return replyParts(body);
}

/** One line of the new words, for a folded card. */
export function freshSnippet(body: string, max = 200): string {
  const fresh = replyParts(body, true).fresh.split('\n');
  const quotedAttribution = (index: number) => {
    const count = attributionAt(fresh, index);
    if (count === 0) return false;
    let next = index + count;
    while (next < fresh.length && !fresh[next]!.trim()) next++;
    return fresh[next]?.trimStart().startsWith('>') ?? false;
  };
  const line = fresh.filter((part, index) => !part.trimStart().startsWith('>') && !quotedAttribution(index) && !(index > 0 && attributionAt(fresh, index - 1) === 2 && quotedAttribution(index - 1))).join(' ').replace(/\s+/g, ' ').trim();
  return line.length > max ? truncate(line, max).replace(/ …$/, '…') : line;
}

const HOUR = 3_600_000;
const DAY = 24 * HOUR;

/**
 * The pause between two messages of a thread, worth showing once it reaches
 * an hour. A second message from the owner two days on reads as a follow-up.
 */
export function gapLabel(
  previous: { sentAt: string; fromMe?: boolean },
  next: { sentAt: string; fromMe?: boolean },
): string {
  const gap = new Date(next.sentAt).getTime() - new Date(previous.sentAt).getTime();
  if (!Number.isFinite(gap) || gap < HOUR) return '';
  const days = Math.floor(gap / DAY);
  const span = days >= 1 ? `${days} ${days === 1 ? 'day' : 'days'}` : `${Math.floor(gap / HOUR)} h`;
  if (previous.fromMe && next.fromMe && days >= 2) return `Followed up after ${span} without a reply`;
  return `${span} later`;
}

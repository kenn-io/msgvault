/**
 * Plain-text helpers that make a mail thread read like a conversation: the
 * new words of each reply apart from the quoted history and the signature,
 * and the time that passed between two messages.
 */

export interface ReplyParts {
  /** What the sender wrote in this message. */
  fresh: string;
  /** The signature, quoted history and forwarded header, in their original order. */
  folded: string;
}

const ATTRIBUTION = /^(?:on|le|am|el|il|op|em)\b.{0,240}?(?:wrote|a écrit|schrieb|escribió|ha scritto|schreef|escreveu)\s*:\s*$/i;
const ORIGINAL_MESSAGE = /^-{2,}\s*(?:original message|message d'origine|ursprüngliche nachricht|forwarded message|message transféré|messaggio originale|mensaje original)\s*-{2,}\s*$/i;
const HEADER_FROM = /^\*?(?:from|de|von|da|van)\s*\*?\s*:/i;
const HEADER_FOLLOW = /^\*?(?:sent|date|envoyé|gesendet|inviato|enviado|to|à|an|subject|objet|betreff)\s*\*?\s*:/i;
const RULE = /^_{8,}\s*$/;
const SIGNATURE = /^-- $/;

function isHeaderBlock(lines: string[], index: number): boolean {
  if (!HEADER_FROM.test(lines[index]!.trim())) return false;
  for (let next = index + 1; next < Math.min(lines.length, index + 5); next++) {
    if (HEADER_FOLLOW.test(lines[next]!.trim())) return true;
  }
  return false;
}

/** The first line where the quoted part of a reply starts, or -1. */
function quoteStart(lines: string[]): number {
  let trailingQuote = lines.length;
  while (trailingQuote > 0 && (lines[trailingQuote - 1]!.trim() === '' || lines[trailingQuote - 1]!.trim().startsWith('>'))) trailingQuote--;
  const quoteBoundary = trailingQuote;
  while (trailingQuote < lines.length && lines[trailingQuote]!.trim() === '') trailingQuote++;
  let signatureEnd = trailingQuote;
  if (trailingQuote < lines.length) {
    const attribution = lines.findIndex((line, index) =>
      (index + 1 >= quoteBoundary && ATTRIBUTION.test(line.trim())) ||
      (index + 2 >= quoteBoundary && index + 1 < lines.length && /^(?:on|le|am)\b/i.test(line.trim()) && ATTRIBUTION.test(`${line.trim()} ${lines[index + 1]!.trim()}`))
    );
    if (attribution >= 0) {
      signatureEnd = attribution;
      while (signatureEnd > 0 && lines[signatureEnd - 1]!.trim() === '') signatureEnd--;
    }
  }
  let lastUnsafeSignatureLine = -1;
  for (let index = 0; index < signatureEnd; index++) {
    const text = lines[index]!.trim();
    if (text.startsWith('>') || ATTRIBUTION.test(text) || /^(?:p\.?s\.?\b)/i.test(text)) lastUnsafeSignatureLine = index;
  }
  for (let index = 0; index < lines.length; index++) {
    const line = lines[index]!.trim();
    if (SIGNATURE.test(lines[index]!.replace(/\r$/, ''))) {
      // Don't hide a reply or a new paragraph after a signature-like separator.
      if (lastUnsafeSignatureLine <= index) return index;
    }
    if (ORIGINAL_MESSAGE.test(line)) return index;
    if (RULE.test(line) && lines.slice(index + 1, index + 3).some((next) => HEADER_FROM.test(next.trim()))) return index;
    if (isHeaderBlock(lines, index)) return index;
    if (trailingQuote < lines.length && ATTRIBUTION.test(line) && index + 1 >= quoteBoundary) return index;
    // Gmail wraps a long attribution: "On Tue, 3 Nov 2026 at 09:12, Ana" / "<ana@x> wrote:".
    if (trailingQuote < lines.length && index + 2 >= quoteBoundary && index + 1 < lines.length && /^(?:on|le|am)\b/i.test(line) && ATTRIBUTION.test(`${line} ${lines[index + 1]!.trim()}`)) {
      return index;
    }
    // A block of "> " lines that runs to the end is quoted history.
    if (line.startsWith('>') && index === trailingQuote) {
      return index;
    }
  }
  return -1;
}

function replyParts(body: string, snippet = false): ReplyParts {
  const text = body.replace(/\r\n?/g, '\n');
  const lines = text.split('\n');
  const start = quoteStart(lines);
  if (start <= 0) {
    // A body that is nothing but a quote (or has no quote) keeps everything visible.
    return { fresh: snippet && start === 0 ? '' : text.trim(), folded: '' };
  }
  const fresh = lines.slice(0, start).join('\n').trim();
  const folded = lines.slice(start).join('\n').trim();
  return fresh === '' ? { fresh: text.trim(), folded: '' } : { fresh, folded };
}

/** Splits a plain-text mail body into the new words and what can fold away. */
export function splitReply(body: string): ReplyParts {
  return replyParts(body);
}

function isQuoteAttribution(lines: string[], index: number): boolean {
  const line = lines[index]!.trim();
  const next = lines[index + 1]?.trim() ?? '';
  return (ATTRIBUTION.test(line) && next.startsWith('>')) ||
    (/^(?:on|le|am)\b/i.test(line) && ATTRIBUTION.test(`${line} ${next}`) && (lines[index + 2]?.trim().startsWith('>') ?? false)) ||
    (index > 0 && /^(?:on|le|am)\b/i.test(lines[index - 1]!.trim()) && ATTRIBUTION.test(`${lines[index - 1]!.trim()} ${line}`) && next.startsWith('>'));
}

/** One line of the new words, for a folded card. */
export function freshSnippet(body: string, max = 200): string {
  const fresh = replyParts(body, true).fresh.split('\n');
  const line = fresh.filter((part, index) => !part.trimStart().startsWith('>') && !isQuoteAttribution(fresh, index)).join(' ').replace(/\s+/g, ' ').trim();
  return line.length > max ? `${line.slice(0, max - 1).trimEnd()}…` : line;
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

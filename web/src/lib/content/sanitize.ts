// kit-ui-check-ignore: this sanitizer handles archived email HTML, not Markdown.
import DOMPurify from 'dompurify';

import { sanitizeInlineStyle } from './style-allowlist';
import { prohibitedRemoteHost } from './url-safety';

export interface ArchivedHTMLSanitizeOptions {
  messageId: number;
  /** Tightens the direct data:-image caps below their hard limits — a test
   * seam mirroring the resolvers' publicationLimits. Values are clamped by
   * hardBoundedLimit and can never raise the hard caps. */
  dataImageLimits?: DataImageLimits;
}

export interface DataImageLimits {
  decodedBytes?: number;
  occurrences?: number;
  serializedBytes?: number;
}

export interface SanitizedArchivedHTML {
  html: string;
  remoteImages: string[];
  inlineImages: ArchivedInlineImage[];
  /** True when the sender authored a visual design (backgrounds or
   * multi-column layout tables). Used to preserve its white canvas in
   * light mode; dark mode adapts email colors unless the reader opts out. */
  designed: boolean;
}

export interface ArchivedInlineImage {
  cid: string;
  alt: string;
}

const EMAIL_TAGS = [
  'a', 'abbr', 'address', 'article', 'b', 'blockquote', 'br', 'caption', 'center', 'cite',
  'code', 'col', 'colgroup', 'dd', 'del', 'details', 'div', 'dl', 'dt', 'em', 'figcaption',
  'figure', 'font', 'footer', 'h1', 'h2', 'h3', 'h4', 'h5', 'h6', 'header', 'hr', 'i',
  'img', 'ins', 'kbd', 'li', 'main', 'mark', 'ol', 'p', 'pre', 'q', 's', 'samp',
  'section', 'small', 'span', 'strike', 'strong', 'sub', 'summary', 'sup', 'table',
  'tbody', 'td', 'tfoot', 'th', 'thead', 'tr', 'tt', 'u', 'ul', 'var'
];

const EMAIL_ATTRIBUTES = [
  'abbr', 'align', 'alt', 'bgcolor', 'border', 'cellpadding', 'cellspacing', 'class', 'color',
  'colspan', 'dir', 'height', 'href', 'id', 'lang', 'rowspan', 'src', 'style', 'title',
  'valign', 'width'
];

// Legacy presentational color attributes old marketing mail relies on: bgcolor
// on table structure, color on font tags. Values must be a hex color or a
// bare color name — never anything URL- or script-shaped.
const PRESENTATIONAL_COLOR = /^(?:#[0-9a-f]{3,8}|[a-z]+)$/i;
const BGCOLOR_ELEMENTS = new Set([
  'table', 'thead', 'tbody', 'tfoot', 'tr', 'td', 'th', 'col', 'colgroup'
]);

function keepPresentationalAttributes(element: HTMLElement): void {
  const style = element.getAttribute('style');
  if (style !== null) {
    const kept = sanitizeInlineStyle(style);
    if (kept === '') element.removeAttribute('style');
    else element.setAttribute('style', kept);
  }
  const bgcolor = element.getAttribute('bgcolor');
  if (bgcolor !== null && (!BGCOLOR_ELEMENTS.has(element.localName) ||
      !PRESENTATIONAL_COLOR.test(bgcolor.trim()))) {
    element.removeAttribute('bgcolor');
  }
  const color = element.getAttribute('color');
  if (color !== null && (element.localName !== 'font' ||
      !PRESENTATIONAL_COLOR.test(color.trim()))) {
    element.removeAttribute('color');
  }
}

const SAFE_DATA_IMAGE = /^data:image\/(?:gif|jpe?g|png|webp);base64,[a-z0-9+/=\s]+$/i;

// Caps for sender-authored data: images, enforced at sanitize time (nothing
// is fetched — the payload is already serialized in the message HTML). The
// values mirror the archived inline-image family in reader/inline-images.ts,
// because a direct data: URI is the same payload a cid: part would resolve
// into: 5 MiB decoded per image, 128 occurrences, 24 MiB serialized per
// document. The counters are independent of the CID/remote resolvers'
// publication budgets, which charge separately after consent.
export const MAX_ARCHIVED_DATA_IMAGE_DECODED_BYTES = 5 * 1024 * 1024;
export const MAX_ARCHIVED_DATA_IMAGE_OCCURRENCES = 128;
export const MAX_ARCHIVED_DATA_IMAGE_SERIALIZED_BYTES = 24 * 1024 * 1024;

/** Clamps an optional limit override into (0, hardLimit]; the hard limit can
 * be tightened but never raised, and undefined keeps the hard limit. */
export function hardBoundedLimit(value: number | undefined, hardLimit: number): number {
  if (value === undefined) return hardLimit;
  if (!Number.isFinite(value) || value <= 0) return 0;
  return Math.min(Math.floor(value), hardLimit);
}

/** Quote chains longer than this collapse behind a "Show quoted text" toggle. */
export const QUOTE_COLLAPSE_THRESHOLD = 300;

const QUOTE_ROOT_SELECTOR = 'blockquote, div[class*="gmail_quote"]';

const BACKGROUND_DECLARATION =
  /(?:^|;)\s*background(?:-color|-image)?\s*:\s*(?!(?:transparent|none|inherit|initial|unset)\s*(?:;|$))/i;

/**
 * Decides whether archived HTML mail carries an authored visual design.
 * Detection runs on the raw message HTML before sanitization so signals
 * the sanitizer drops — style elements, background-image declarations —
 * still count. Because the input is sender-controlled and unsanitized, the
 * parse MUST stay inert: DOMParser documents have no browsing context, so
 * no subresource (tracking pixel, iframe, stylesheet) is ever fetched.
 * Never swap this for innerHTML on a div — even a detached div fetches
 * <img src> in Chromium, leaking IP and message-open time to the sender.
 * The regression test lives in tests/conversation-content-frame.spec.ts.
 *
 * Designed mail: any background color/image declaration or a layout table
 * wider than one column. Text color alone is deliberately not a signal:
 * inline colors now survive sanitization, and a colored signature in an
 * otherwise plain reply must stay theme-native. Plain replies (paragraphs,
 * breaks, quote chains) stay theme-native.
 */
export function detectDesignedEmail(input: string): boolean {
  const parsed = new DOMParser().parseFromString(input, 'text/html');
  for (const style of parsed.querySelectorAll('style')) {
    if (/background(?:-color|-image)?\s*:/i.test(style.textContent ?? '')) return true;
  }
  for (const element of [parsed.body, ...parsed.body.querySelectorAll<HTMLElement>('*')]) {
    if (element.hasAttribute('bgcolor') || element.hasAttribute('background')) return true;
    if (BACKGROUND_DECLARATION.test(element.getAttribute('style') ?? '')) return true;
    if (element.localName === 'tr') {
      let cells = 0;
      for (const child of element.children) {
        if (child.localName === 'td' || child.localName === 'th') cells += 1;
      }
      if (cells >= 2) return true;
    }
  }
  return false;
}

/**
 * Parses HTML into a detached template element. Template contents belong
 * to a contents-owner document without a browsing context, so parsing is
 * inert: no subresources load and no scripts run. Every parse of HTML
 * that may still carry sender-controlled remote URLs must go through this
 * (or DOMParser) — innerHTML on a div, even detached, fetches <img src>
 * in Chromium and would fire tracking pixels before sanitization.
 */
export function inertTemplate(html: string): HTMLTemplateElement {
  const template = document.createElement('template');
  template.innerHTML = html;
  return template;
}

type RemoteImageSource =
  | { kind: 'public'; url: string }
  | { kind: 'private' }
  | { kind: 'invalid' };

function classifyRemoteImageSource(value: string): RemoteImageSource {
  try {
    if (/[;\u0000-\u001f\u007f]/.test(value)) return { kind: 'invalid' };
    const url = /^https?:\/\//i.test(value)
      ? new URL(value)
      : value.startsWith('//') ? new URL(`https:${value}`) : undefined;
    if (!url || (url.protocol !== 'https:' && url.protocol !== 'http:')) {
      return { kind: 'invalid' };
    }
    if (url.username || url.password) return { kind: 'invalid' };
    // Private destinations (loopback/RFC 1918/link-local addresses, reserved
    // names) are prohibited outright — a consented image load must never
    // reach services on the reader's own machine or network. This gate is a
    // cheap pre-filter: consented loads go through the daemon's hardened
    // image proxy, which re-validates the hostname, every resolved address,
    // and every redirect hop server-side (closing DNS rebinding, which the
    // browser cannot detect); see url-safety.ts.
    if (prohibitedRemoteHost(url.hostname)) return { kind: 'private' };
    url.hash = '';
    return { kind: 'public', url: url.toString() };
  } catch {
    return { kind: 'invalid' };
  }
}

export function imagePlaceholderBlock(document: Document, caption: string): HTMLElement {
  const placeholder = document.createElement('span');
  placeholder.setAttribute('data-archived-image-placeholder', '');
  const glyph = document.createElement('span');
  glyph.setAttribute('data-archived-image-glyph', '');
  glyph.setAttribute('aria-hidden', 'true');
  const label = document.createElement('span');
  label.setAttribute('data-archived-image-caption', '');
  label.textContent = caption;
  placeholder.append(glyph, label);
  return placeholder;
}

function blockedImage(document: Document, alt: string, index: number): HTMLElement {
  const placeholder = imagePlaceholderBlock(document, alt || 'Remote image');
  placeholder.setAttribute('data-archived-remote-image', String(index));
  placeholder.setAttribute('data-archived-remote-alt', alt);
  placeholder.setAttribute('title', `Remote image not loaded${alt ? `: ${alt}` : ''}`);
  return placeholder;
}

function inlineImagePlaceholder(document: Document, alt: string, index: number): HTMLElement {
  const placeholder = document.createElement('span');
  placeholder.setAttribute('data-archived-inline-image', String(index));
  placeholder.textContent = `Inline image loading${alt ? `: ${alt}` : ''}`;
  return placeholder;
}

/**
 * Sanitizes sender-controlled archived HTML before it is put into srcdoc.
 * Remote URLs are returned to the shell separately and are never retained in
 * the archived DOM: after explicit consent the shell fetches them through
 * the daemon's hardened image proxy and injects data: images instead.
 */
export function sanitizeArchivedHTML(
  input: string,
  options: ArchivedHTMLSanitizeOptions
): SanitizedArchivedHTML {
  const source = inertTemplate(input);
  for (const container of source.content.querySelectorAll('svg, math')) {
    container.replaceWith(document.createTextNode(container.textContent ?? ''));
  }
  const sanitized = DOMPurify.sanitize(source.innerHTML, {
    ALLOWED_TAGS: EMAIL_TAGS,
    ALLOWED_ATTR: EMAIL_ATTRIBUTES,
    ALLOW_DATA_ATTR: false,
    ALLOW_ARIA_ATTR: false,
    FORBID_CONTENTS: ['script', 'style', 'template', 'noscript'],
    SANITIZE_NAMED_PROPS: true
  });
  // DOMPurify output still carries remote img URLs at this point (they are
  // stripped to placeholders in the loop below), so this parse must be inert.
  const template = inertTemplate(sanitized);
  const remoteImages: string[] = [];
  const inlineImages: ArchivedInlineImage[] = [];
  const maxDataImageDecodedBytes = hardBoundedLimit(
    options.dataImageLimits?.decodedBytes,
    MAX_ARCHIVED_DATA_IMAGE_DECODED_BYTES
  );
  const maxDataImageOccurrences = hardBoundedLimit(
    options.dataImageLimits?.occurrences,
    MAX_ARCHIVED_DATA_IMAGE_OCCURRENCES
  );
  const maxDataImageSerializedBytes = hardBoundedLimit(
    options.dataImageLimits?.serializedBytes,
    MAX_ARCHIVED_DATA_IMAGE_SERIALIZED_BYTES
  );
  let dataImageOccurrences = 0;
  let dataImageSerializedBytes = 0;

  for (const element of template.content.querySelectorAll<HTMLElement>('*')) {
    for (const attribute of [...element.attributes]) {
      const name = attribute.name.toLowerCase();
      if (name.startsWith('on') || [
        'accesskey', 'autofocus', 'contenteditable', 'draggable', 'form', 'formaction',
        'name', 'nonce', 'ping', 'popover', 'srcdoc', 'srcset', 'tabindex', 'target'
      ].includes(name)) {
        element.removeAttribute(attribute.name);
      }
    }
    keepPresentationalAttributes(element);

    if (element instanceof HTMLAnchorElement) {
      const href = element.getAttribute('href')?.trim() ?? '';
      if (!href.startsWith('#')) element.removeAttribute('href');
    }
    if (!(element instanceof HTMLImageElement)) continue;

    const source = element.getAttribute('src')?.trim() ?? '';
    if (/^cid:/i.test(source)) {
      const cid = source.slice(source.indexOf(':') + 1);
      const alt = element.getAttribute('alt') ?? '';
      const index = inlineImages.push({ cid, alt }) - 1;
      element.replaceWith(inlineImagePlaceholder(document, alt, index));
      continue;
    }
    if (/^data:/i.test(source)) {
      // Decoded size is estimated from the base64 payload: 3 bytes per 4
      // chars, ignoring padding precision. The data URL is ASCII, so
      // source.length is its exact serialized byte charge against the
      // per-document budget.
      const decodedBytes = Math.floor(((source.length - source.indexOf(',') - 1) * 3) / 4);
      const allowed = SAFE_DATA_IMAGE.test(source) &&
        decodedBytes <= maxDataImageDecodedBytes &&
        dataImageOccurrences < maxDataImageOccurrences &&
        dataImageSerializedBytes + source.length <= maxDataImageSerializedBytes;
      if (allowed) {
        dataImageOccurrences += 1;
        dataImageSerializedBytes += source.length;
        continue;
      }
      // Disallowed payloads (data:image/svg+xml, non-image or non-base64
      // data:) and over-budget images render as the URL-free unavailable
      // placeholder, matching the private-remote-image copy.
      const alt = element.getAttribute('alt') ?? '';
      element.replaceWith(
        imagePlaceholderBlock(document, `Image unavailable${alt ? `: ${alt}` : ''}`)
      );
      continue;
    }
    const remote = classifyRemoteImageSource(source);
    if (remote.kind === 'public') {
      // Public remote images always become indexed placeholders — the
      // sanitized DOM never carries a sender URL. On consent the shell
      // fetches each URL through the daemon's hardened proxy and swaps the
      // placeholder for a data: image (see reader/remote-images.ts).
      const index = remoteImages.push(remote.url) - 1;
      element.replaceWith(blockedImage(document, element.getAttribute('alt') ?? '', index));
      continue;
    }
    if (remote.kind === 'private') {
      // Never loadable, so never offered for consent: the image renders as
      // the unavailable placeholder and its URL is not retained anywhere.
      const alt = element.getAttribute('alt') ?? '';
      element.replaceWith(
        imagePlaceholderBlock(document, `Image unavailable${alt ? `: ${alt}` : ''}`)
      );
      continue;
    }
    element.removeAttribute('src');
  }

  collapseQuoteChains(template.content);

  return {
    html: template.innerHTML,
    remoteImages,
    inlineImages,
    designed: detectDesignedEmail(input)
  };
}

/**
 * Outlook marks where the quoted history starts (an empty #appendonsend, then
 * a rule and the #divRplyFwdMsg header) but leaves the history as siblings
 * that run to the end of the body. Gathers the marker and everything after it
 * into one container, so it folds like a Gmail quote.
 */
function wrapOutlookHistory(content: DocumentFragment): void {
  // DOMPurify prefixes ids (SANITIZE_NAMED_PROPS), so match on the end.
  const marker = Array.from(content.querySelectorAll<HTMLElement>('[id$="appendonsend"], [id*="divRplyFwdMsg"]'))
    .find((element) => !element.closest(QUOTE_ROOT_SELECTOR));
  const parent = marker?.parentNode;
  if (!marker || !parent) return;
  let start: ChildNode = marker;
  const previous = marker.previousElementSibling;
  if (!marker.id.endsWith('appendonsend') && previous?.tagName === 'HR') start = previous;
  const before = document.createRange();
  before.selectNodeContents(content);
  before.setEndBefore(start);
  const fresh = before.cloneContents();
  for (const element of fresh.querySelectorAll<HTMLElement>(`${QUOTE_ROOT_SELECTOR}, [hidden], [style]`)) {
    if (element.matches(QUOTE_ROOT_SELECTOR) || element.hasAttribute('hidden') || element.style.display === 'none' || element.style.visibility === 'hidden') element.remove();
  }
  if (!(fresh.textContent ?? '').trim() && !fresh.querySelector('img, video, audio')) return;
  const range = document.createRange();
  range.selectNodeContents(content);
  range.setStartBefore(start);
  const history = document.createElement('div');
  history.className = 'gmail_quote';
  history.setAttribute('data-archived-outlook-history', '');
  history.append(range.extractContents());
  range.insertNode(history);
}

/**
 * Marks top-level quote blocks (blockquote and Gmail quote containers) for
 * muted styling and folds long chains behind a native details/summary toggle
 * so the frame needs no additional script for Show/Hide quoted text.
 */
function collapseQuoteChains(content: DocumentFragment): void {
  wrapOutlookHistory(content);
  for (const root of content.querySelectorAll<HTMLElement>(QUOTE_ROOT_SELECTOR)) {
    if (root.parentElement?.closest(QUOTE_ROOT_SELECTOR)) continue;
    root.setAttribute('data-archived-quote', '');
    const long = (root.textContent ?? '').trim().length > QUOTE_COLLAPSE_THRESHOLD ||
      root.querySelector(QUOTE_ROOT_SELECTOR) !== null ||
      root.hasAttribute('data-archived-outlook-history');
    if (!long || root.closest('details') !== null) continue;
    const details = document.createElement('details');
    details.setAttribute('data-archived-quote-toggle', '');
    const summary = document.createElement('summary');
    const show = document.createElement('span');
    show.setAttribute('data-archived-quote-show', '');
    show.textContent = 'Show quoted text';
    const hide = document.createElement('span');
    hide.setAttribute('data-archived-quote-hide', '');
    hide.textContent = 'Hide quoted text';
    summary.append(show, hide);
    root.replaceWith(details);
    details.append(summary, root);
  }
}

import { stubOperationStatus } from './kit-ui';
import { expect, test } from '@playwright/test';
import { setKitTheme } from './kit-ui';

test.beforeEach(async ({ page }) => {
  await page.route('**/api/v1/saved-views', route => route.fulfill({ json: { saved_views: [] } }));
  await stubOperationStatus(page);
  await page.route('**/api/v1/sources/status', route => route.fulfill({ json: { sources: [] } }));
});

const row = {
  key: 'source:1:message:source-1',
  kind: 'message',
  message_type: 'email',
  conversation_type: 'email_thread',
  title: 'Archived security fixture',
  preview: 'A synthetic archived message',
  occurred_at: '2026-07-18T12:00:00Z',
  source_id: 1,
  source_identifier: 'archive@example.com',
  source_type: 'synthetic',
  participant_labels: ['Example Person'],
  participant_ids: [1],
  attachment_count: 0,
  attachment_size: 0,
  has_attachments: false,
  deleted_from_source: false,
  message_count: 1,
  anchor_message_id: 42,
  conversation_id: 7,
  match: {}
};

test('archived content has an opaque capability boundary and durable conversation history', async ({ page, baseURL }) => {
  const directSenderRequests: string[] = [];
  const proxiedImageRequests: Array<{ url: string | null; cookie?: string }> = [];
  const unintendedRequests: string[] = [];
  const inlineRequests: Array<{ url: string; cookie?: string }> = [];
  let releaseInitialInline!: () => void;
  const initialInlineGate = new Promise<void>((resolve) => { releaseInitialInline = resolve; });
  let delayInitialInline = true;
  let releaseRemoteImage!: () => void;
  const remoteImageGate = new Promise<void>((resolve) => { releaseRemoteImage = resolve; });
  if (!baseURL) throw new Error('Playwright baseURL is required');
  await page.context().addCookies([{
    name: 'msgvault_session', value: 'synthetic-session', url: new URL(baseURL).origin
  }]);
  await page.route('**/api/session', (route) =>
    route.fulfill({ json: { auth_mode: 'session', https: false, plain_http_warning: false } })
  );
  await page.route('**/api/v1/explore', (route) => route.fulfill({ json: {
    rows: [row], total_count: 1, cache_revision: 'cache-reader', search_provenance: {}
  } }));
  await page.route('**/api/v1/conversations/7**', (route) => route.fulfill({ json: {
    id: 7,
    anchor_id: Number(new URL(route.request().url()).searchParams.get('anchor')),
    messages: [42, 43].map((id) => ({
      id,
      conversation_id: 7,
      subject: `${row.title} ${id}`,
      message_type: 'email',
      from: 'alice@example.com',
      to: ['bob@example.com'],
      sent_at: row.occurred_at,
      snippet: row.preview,
      labels: [],
      has_attachments: false,
      size_bytes: 10,
      body: 'Plain archived body',
      body_html: [
        '<button autofocus accesskey="x">Close inspector</button>',
        '<form action="https://collector.example/submit"><input name="secret"></form>',
        '<svg><a xlink:href="https://collector.example/svg"><text>SVG text</text></a></svg>',
        '<p style="background:u/**/rl(https://collector.example/comment-css)">Safe archived words</p>',
        '<p style="background:\\75\\72\\6c(https://collector.example/escaped-css)">Escaped CSS words</p>',
        '<img src="cid:logo@example.com" alt="Inline logo">',
        '<img src="https://images.example/chart.png?token=synthetic" alt="Chart">'
      ].join(''),
      attachments: []
    })),
    has_before: false,
    has_after: false,
    total: 2
  } }));
  await page.route('**/api/v1/messages/*/inline?**', async (route) => {
    inlineRequests.push({
      url: route.request().url(),
      cookie: route.request().headers()['cookie']
    });
    if (new URL(route.request().url()).pathname.includes('/messages/43/')) {
      await route.fulfill({ status: 404, contentType: 'application/json', body: '{"error":"missing"}' });
      return;
    }
    if (delayInitialInline) {
      delayInitialInline = false;
      await initialInlineGate;
    }
    await route.fulfill({
      contentType: 'image/png',
      body: Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=', 'base64')
    });
  });
  await page.route('https://collector.example/**', async (route) => {
    unintendedRequests.push(route.request().url());
    await route.abort();
  });
  // The browser must never contact the sender host directly — consented
  // remote images travel through the daemon's SSRF-hardened proxy instead.
  await page.route('https://images.example/**', async (route) => {
    directSenderRequests.push(route.request().url());
    await route.abort();
  });
  await page.route('**/api/v1/content/remote-image**', async (route) => {
    proxiedImageRequests.push({
      url: (route.request().postDataJSON() as { url: string }).url,
      cookie: route.request().headers()['cookie']
    });
    await remoteImageGate;
    await route.fulfill({
      contentType: 'image/png',
      body: Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=', 'base64')
    });
  });

  const explore = encodeURIComponent(JSON.stringify({ workspace: 'everything' }));
  await page.goto(`/?feature=reader-security&explore=${explore}`);
  const grid = page.getByRole('grid', { name: 'Messages results' });
  await expect(grid.getByText(row.title)).toBeVisible();
  await grid.focus();
  const priorURL = page.url();
  await page.keyboard.press('Enter');

  // The reading pane opens straight into the thread: the anchor message is
  // expanded and its archived body renders directly, with no entry gating.
  const reading = page.getByRole('complementary', { name: `Reading pane: ${row.title}` });
  await expect(reading).toBeVisible();
  const anchorCard = page.locator('[data-message-id="42"]');
  const frame = anchorCard.locator('iframe[title="Message body"]');
  await expect(anchorCard.getByText('Preparing message…')).toBeVisible();
  await expect(frame).toHaveCount(0);
  releaseInitialInline();
  await expect(frame).toHaveCount(1);
  await expect(frame).toHaveAttribute('sandbox', 'allow-scripts');
  await expect(frame).not.toHaveAttribute('sandbox', /allow-same-origin/);
  const frameHandle = await frame.elementHandle();
  const contentFrame = await frameHandle?.contentFrame();
  expect(contentFrame).not.toBeNull();
  expect(await contentFrame!.evaluate(() => origin)).toBe('null');
  await expect(frame.contentFrame().getByText('Safe archived words')).toBeVisible();
  await expect(frame.contentFrame().getByText('Escaped CSS words')).toBeVisible();
  await expect(frame.contentFrame().getByRole('button')).toHaveCount(0);
  await expect(frame.contentFrame().locator('img[alt="Inline logo"]')).toHaveAttribute('src', /^data:image\/png;base64,/);
  await expect.poll(() => inlineRequests.length).toBe(1);
  expect(inlineRequests[0]?.url).toContain('cid=logo%40example.com');
  expect(inlineRequests[0]?.cookie).toContain('msgvault_session=synthetic-session');
  const initialCSP = await frame.contentFrame().locator('meta[http-equiv="Content-Security-Policy"]').getAttribute('content');
  expect(initialCSP).toContain('img-src data:');
  // Only shell-origin static assets may execute or style; images stay data:.
  const imgDirective = initialCSP?.split(';').find((directive) => directive.trim().startsWith('img-src'));
  expect(imgDirective?.trim()).toBe('img-src data:');
  const shellOrigin = new URL(page.url()).origin;
  expect(initialCSP).toContain(`script-src ${shellOrigin}/archived-frame.js`);
  // Inline allowance is scoped to style attributes (sanitizer-allowlisted
  // declarations only); scripts and stylesheet elements never get it.
  expect(initialCSP).toContain("style-src-attr 'unsafe-inline'");
  expect(initialCSP).not.toMatch(/script-src[^;]*'unsafe-inline'/);
  expect(initialCSP).not.toMatch(/style-src(?:-elem)? [^;]*'unsafe-inline'/);
  expect(directSenderRequests).toEqual([]);
  expect(proxiedImageRequests).toEqual([]);
  expect(unintendedRequests).toEqual([]);
  const archivedDocument = await frame.getAttribute('srcdoc');
  expect(archivedDocument).toContain(`data-bridge-origin="${shellOrigin}"`);
  expect(archivedDocument).not.toMatch(/<script>|<style>/);

  // The bridge sizes the frame to its content — the height must leave the
  // shell's compact default, and the archived document itself must not
  // scroll internally (the thread is the only scroller).
  await expect.poll(async () => Number.parseFloat(await frame.evaluate(
    (element: HTMLIFrameElement) => element.style.height
  ))).toBeGreaterThan(96);
  await expect.poll(() => frame.contentFrame().locator('html').evaluate((html) =>
    html.scrollHeight - html.clientHeight
  )).toBeLessThanOrEqual(1);

  // Re-embedding the exact document below an opaque unexpected parent cannot
  // receive bridge messages because targetOrigin remains pinned to the shell.
  await page.evaluate((srcdoc) => {
    const host = document.createElement('iframe');
    host.title = 'Unexpected archived content parent';
    host.setAttribute('sandbox', 'allow-scripts');
    host.srcdoc = '<body data-received="no"><script>addEventListener("message",()=>document.body.dataset.received="yes")<\/script><iframe title="Re-embedded archived content" sandbox="allow-scripts"></iframe></body>';
    document.body.append(host);
  }, archivedDocument);
  const outerFrame = await page.getByTitle('Unexpected archived content parent').contentFrame();
  await outerFrame.getByTitle('Re-embedded archived content').evaluate((element, srcdoc) => {
    element.setAttribute('srcdoc', srcdoc ?? '');
  }, archivedDocument);
  const unexpectedFrame = outerFrame.getByTitle('Re-embedded archived content').contentFrame();
  await unexpectedFrame.locator('body').evaluate((body) => {
    body.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
  });
  await expect.poll(() => outerFrame.locator('body').getAttribute('data-received')).toBe('no');

  const thread = page.getByRole('region', { name: 'Conversation thread' });
  const nonce = await frame.contentFrame().locator('html').getAttribute('data-bridge-nonce');
  expect(nonce).toBeTruthy();

  // Wrong source, wrong nonce, an extra field, and an oversized scroll delta
  // must all be ignored by the bridge.
  const priorScroll = await thread.evaluate((element) => element.scrollTop);
  await page.evaluate((frameNonce) => {
    postMessage({
      channel: 'msgvault-archived-content', nonce: frameNonce,
      type: 'key', key: 'Escape'
    }, '*');
  }, nonce);
  await contentFrame!.evaluate(() => parent.postMessage({
    channel: 'msgvault-archived-content', nonce: 'wrong', type: 'key', key: 'Escape'
  }, '*'));
  await contentFrame!.evaluate((frameNonce) => parent.postMessage({
    channel: 'msgvault-archived-content', nonce: frameNonce,
    type: 'key', key: 'Escape', extra: true
  }, '*'), nonce);
  await contentFrame!.evaluate((frameNonce) => parent.postMessage({
    channel: 'msgvault-archived-content', nonce: frameNonce,
    type: 'scroll', deltaY: 10_001
  }, '*'), nonce);
  await expect(thread).not.toBeFocused();
  expect(await thread.evaluate((element) => element.scrollTop)).toBe(priorScroll);

  // The exact expected frame message hands focus back out to the thread.
  await contentFrame!.evaluate((frameNonce) => parent.postMessage({
    channel: 'msgvault-archived-content', nonce: frameNonce,
    type: 'key', key: 'Escape'
  }, '*'), nonce);
  await expect(thread).toBeFocused();

  // Remote-image consent rebuilds the document: the old frame is detached
  // first, and the image is fetched by the authenticated shell through the
  // daemon proxy — the sender host still sees zero browser requests.
  await page.getByRole('button', { name: 'Load 1 remote image' }).click();
  await expect(page.getByText('1 remote image is not loaded.')).toHaveCount(0);
  expect(await frameHandle!.evaluate((element) => element.isConnected)).toBe(false);
  await expect.poll(() => proxiedImageRequests.length).toBe(1);
  expect(proxiedImageRequests[0]?.url).toBe('https://images.example/chart.png?token=synthetic');
  expect(proxiedImageRequests[0]?.cookie).toContain('msgvault_session=synthetic-session');
  expect(directSenderRequests).toEqual([]);
  expect(unintendedRequests).toEqual([]);
  releaseRemoteImage();
  const consentedNonce = await frame.contentFrame().locator('html').getAttribute('data-bridge-nonce');
  expect(consentedNonce).toBeTruthy();
  expect(consentedNonce).not.toBe(nonce);
  // The consented document embeds the proxied bytes as data: and its CSP
  // still allowlists no remote origin — even after consent, the frame's
  // browsing context cannot reach the sender.
  await expect(frame.contentFrame().locator('img[alt="Chart"]')).toHaveAttribute('src', /^data:image\/png;base64,/);
  const consentedCSP = await frame.contentFrame().locator('meta[http-equiv="Content-Security-Policy"]').getAttribute('content');
  const consentedImgDirective = consentedCSP?.split(';').find((directive) => directive.trim().startsWith('img-src'));
  expect(consentedImgDirective?.trim()).toBe('img-src data:');
  expect(directSenderRequests).toEqual([]);

  // Browser Back closes the reading pane, restores the pre-open URL, and
  // returns focus to the grid.
  const restoredResults = page.waitForResponse((response) =>
    new URL(response.url()).pathname === '/api/v1/explore'
  );
  await page.evaluate(() => history.back());
  await expect(reading).toBeHidden();
  await expect(grid).toBeFocused();
  expect(page.url()).toBe(priorURL);

  // Focus can return before Back's results reload finishes. Wait for the
  // restored row before sending a command that opens it.
  await restoredResults;
  await expect(grid.getByText(row.title)).toBeVisible();

  // Reopening and expanding the peer message keeps the anchor expanded and
  // renders the peer's own frame, whose missing inline image degrades to a
  // visible placeholder.
  await page.keyboard.press('Enter');
  await expect(reading).toBeVisible();
  // The reopened pane rebuilds the anchor's frame asynchronously: the
  // "Preparing message…" placeholder is replaced by a 96px iframe, which the
  // bridge's height report then grows to content height. Each step shifts the
  // collapsed peer button down in a single frame, so a click resolved against
  // the earlier layout dispatches onto the anchor's sandboxed iframe and is
  // swallowed. Wait for the final shift — the bridge height report — before
  // clicking, as the first-open path above already does.
  await expect(frame).toHaveCount(1);
  await expect.poll(async () => Number.parseFloat(await frame.evaluate(
    (element: HTMLIFrameElement) => element.style.height
  ))).toBeGreaterThan(96);
  await reading.getByRole('button', { name: 'Expand message 43 from alice@example.com' }).click();
  const peerCard = page.locator('[data-message-id="43"]');
  await expect(peerCard).toHaveAttribute('aria-current', 'true');
  const peerFrame = peerCard.locator('iframe[title="Message body"]');
  await expect(peerFrame.contentFrame().getByText('Inline image unavailable: Inline logo')).toBeVisible();
  await expect(frame).toHaveCount(1);

  // Escape closes the pane from anywhere in it, restoring URL and grid focus.
  await page.keyboard.press('Escape');
  await expect(reading).toBeHidden();
  await expect(grid).toBeFocused();
  expect(page.url()).toBe(priorURL);
});

// Regression guard for the content pipeline's inert-parse invariant: raw
// sender HTML is parsed (designed-mail detection, sanitization, inline-image
// reassembly) before remote URLs are stripped. Those parses must never fetch
// — a leaky parse (e.g. innerHTML on a detached div) fires tracking pixels
// on mere message open, leaking IP, timestamp, and a read receipt. Even the
// explicit "Load images" consent never contacts the sender host from the
// browser: only the daemon proxy fetches, and only the img URL — never the
// iframe/link URLs the sanitizer strips.
test('opening a message fires no sender-host request until images are enabled', async ({ page, baseURL }) => {
  const sentinelRequests: string[] = [];
  const proxiedURLs: Array<string | null> = [];
  if (!baseURL) throw new Error('Playwright baseURL is required');
  await page.context().addCookies([{
    name: 'msgvault_session', value: 'synthetic-session', url: new URL(baseURL).origin
  }]);
  await page.route('**/api/session', (route) =>
    route.fulfill({ json: { auth_mode: 'session', https: false, plain_http_warning: false } })
  );
  await page.route('**/api/v1/explore', (route) => route.fulfill({ json: {
    rows: [row], total_count: 1, cache_revision: 'cache-tracking', search_provenance: {}
  } }));
  await page.route('**/api/v1/conversations/7**', (route) => route.fulfill({ json: {
    id: 7,
    anchor_id: 42,
    messages: [{
      id: 42,
      conversation_id: 7,
      subject: row.title,
      message_type: 'email',
      from: 'alice@example.com',
      to: ['bob@example.com'],
      sent_at: row.occurred_at,
      snippet: row.preview,
      labels: [],
      has_attachments: false,
      size_bytes: 10,
      body: 'Plain archived body',
      body_html: [
        '<table bgcolor="#0b5cad"><tr><td>Designed</td><td>newsletter</td></tr></table>',
        '<img src="https://tracking.example/pixel.gif" width="1" height="1" alt="">',
        '<iframe src="https://tracking.example/frame.html"></iframe>',
        '<link rel="stylesheet" href="https://tracking.example/style.css">',
        '<p>Tracked archived words</p>'
      ].join(''),
      attachments: []
    }],
    has_before: false,
    has_after: false,
    total: 1
  } }));
  await page.route('https://tracking.example/**', async (route) => {
    sentinelRequests.push(route.request().url());
    await route.abort();
  });
  await page.route('**/api/v1/content/remote-image**', async (route) => {
    proxiedURLs.push((route.request().postDataJSON() as { url: string }).url);
    await route.fulfill({
      contentType: 'image/png',
      body: Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=', 'base64')
    });
  });

  const explore = encodeURIComponent(JSON.stringify({ workspace: 'everything' }));
  await page.goto(`/?feature=reader-security&explore=${explore}`);
  const grid = page.getByRole('grid', { name: 'Messages results' });
  await expect(grid.getByText(row.title)).toBeVisible();
  await grid.focus();
  await page.keyboard.press('Enter');

  // The archived body renders fully — raw HTML has been parsed, sanitized,
  // and reassembled — yet the sender's host has seen nothing.
  const frame = page.locator('[data-message-id="42"]').locator('iframe[title="Message body"]');
  await expect(frame.contentFrame().getByText('Tracked archived words')).toBeVisible();
  await expect(page.getByRole('button', { name: 'Load 1 remote image' })).toBeVisible();
  expect(sentinelRequests).toEqual([]);
  expect(proxiedURLs).toEqual([]);

  // Explicit consent proxies exactly the blocked img URL through the daemon;
  // the sender host never sees a browser request, and the iframe and
  // stylesheet URLs the sanitizer removed stay unfetched forever.
  await page.getByRole('button', { name: 'Load 1 remote image' }).click();
  await expect.poll(() => proxiedURLs.length).toBe(1);
  await expect(frame.contentFrame().locator('img[src^="data:image/png;base64,"]')).toHaveCount(1);
  expect(proxiedURLs).toEqual(['https://tracking.example/pixel.gif']);
  expect(sentinelRequests).toEqual([]);
});

test.describe('designed archived mail', () => {
  test.beforeEach(async ({ page }) => {
    await page.addInitScript(() => {
      sessionStorage.setItem('msgvault.appearance.override', JSON.stringify({ theme: 'dark' }));
    });
    await page.route('**/api/session', (route) => route.fulfill({ json: {
      auth_mode: 'loopback', https: false, plain_http_warning: false
    } }));
    await page.route('**/api/v1/explore', (route) => route.fulfill({ json: {
      rows: [row], total_count: 1, cache_revision: 'cache-mail-theme', search_provenance: {}
    } }));
    await page.route('**/api/v1/conversations/7**', (route) => route.fulfill({ json: {
      id: 7, anchor_id: 42, has_before: false, has_after: false, total: 1,
      messages: [{
        id: 42, conversation_id: 7, subject: row.title, message_type: 'email',
        from: 'alice@example.com', to: ['bob@example.com'], sent_at: row.occurred_at,
        snippet: row.preview, labels: [], has_attachments: false, size_bytes: 10,
        body: 'A designed email', attachments: [],
        body_html: '<table bgcolor="#ffffff"><tr><td style="color: #111111; background-color: #ffffff"><p>Designed email text</p><a href="https://example.com" style="color: #112233">Read more</a><img alt="Embedded image" src="data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="></td></tr></table>' +
          '<blockquote><p style="color: #111111">Quoted paragraph</p><blockquote><div>Nested quote</div><a href="https://example.com"><span>Quoted link</span></a></blockquote></blockquote>' +
          '<div class="gmail_quote"><div style="color: #111111">Gmail quoted text</div></div>'
      }]
    } }));
  });

  test('archived mail follows live themes, original colors, and scrollbar palette', async ({ page }) => {
    await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    await expect(page.locator('html')).toHaveClass(/dark/);
    await page.getByRole('grid', { name: 'Messages results' }).getByText(row.title).click();
    const content = page.locator('iframe[title="Message body"]').contentFrame();
    const framePolicy = await content.locator('html').evaluate((html) => {
      const brandURL = html.querySelector<HTMLLinkElement>('link[href*="brand"]')?.href;
      const policy = html.querySelector<HTMLMetaElement>(
        'meta[http-equiv="Content-Security-Policy"]'
      )?.content ?? '';
      const styleSource = policy
        .split(';')
        .map((directive) => directive.trim())
        .find((directive) => directive.startsWith('style-src '));
      return { brandURL, styleSource };
    });
    expect(framePolicy.brandURL).toBeTruthy();
    expect(framePolicy.styleSource?.split(/\s+/)).toContain(framePolicy.brandURL);
    const appColor = (token: string) => page.evaluate((name) => {
      const probe = document.createElement('div');
      probe.style.color = `var(${name})`;
      document.body.append(probe);
      const color = getComputedStyle(probe).color;
      probe.remove();
      return color;
    }, token);
    const darkText = await appColor('--text-primary');
    const darkMuted = await appColor('--text-muted');
    const darkLink = await appColor('--accent-blue');
    await expect(content.getByText('Designed email text')).toHaveCSS('color', darkText);
    const resolvedAppThumb = () => page.evaluate(() => {
      const probe = document.createElement('div');
      probe.style.backgroundColor = 'var(--scrollbar-thumb)';
      document.body.append(probe);
      const color = getComputedStyle(probe).backgroundColor;
      probe.remove();
      return color;
    });
    let appThumb = await resolvedAppThumb();
    await expect.poll(() => content.locator('html').evaluate((element) => getComputedStyle(element, '::-webkit-scrollbar-thumb').backgroundColor)).toBe(appThumb);
    await expect(content.locator('table')).toHaveCSS('background-color', 'rgba(0, 0, 0, 0)');
    await expect(content.locator('a').filter({ hasText: 'Read more' })).toHaveCSS('color', darkLink);
    await expect(content.getByRole('img', { name: 'Embedded image' })).toHaveCSS('filter', 'none');
    const showQuote = content.getByText('Show quoted text');
    await expect.soft(showQuote).toHaveCSS('color', darkMuted);
    await showQuote.hover();
    await expect.soft(showQuote).toHaveCSS('color', darkText);
    await showQuote.click();
    await page.mouse.move(0, 0);
    await expect.soft(content.getByText('Hide quoted text')).toHaveCSS('color', darkMuted);
    for (const text of ['Quoted paragraph', 'Nested quote', 'Gmail quoted text']) {
      await expect.soft(content.getByText(text, { exact: true })).toHaveCSS('color', darkMuted);
    }
    await expect(content.getByText('Quoted link', { exact: true })).toHaveCSS('color', darkLink);
    await page.getByRole('button', { name: 'Use original colors' }).click();
    await expect(content.getByText('Designed email text')).toHaveCSS('color', 'rgb(17, 17, 17)');
    await expect(content.locator('table')).toHaveCSS('background-color', 'rgb(255, 255, 255)');
    await page.getByRole('button', { name: 'Use app colors' }).click();
    await expect(content.getByText('Designed email text')).toHaveCSS('color', darkText);
    // Change the actual shell theme while the same email remains open.
    await setKitTheme(page, 'light');
    await expect(content.getByText('Designed email text')).toHaveCSS('color', 'rgb(17, 17, 17)');
    appThumb = await resolvedAppThumb();
    await expect.poll(() => content.locator('html').evaluate((element) => getComputedStyle(element, '::-webkit-scrollbar-thumb').backgroundColor)).toBe(appThumb);
    await setKitTheme(page, 'dark');
    await expect(content.getByText('Designed email text')).toHaveCSS('color', darkText);
  });

  test('wide archived mail fits its visible 8px arrowless scrollbar', async ({ page }) => {
    await page.route('**/api/v1/conversations/7**', (route) => route.fulfill({ json: {
      id: 7, anchor_id: 42, has_before: false, has_after: false, total: 1,
      messages: [{
        id: 42, conversation_id: 7, subject: row.title, message_type: 'email',
        from: 'alice@example.com', to: ['bob@example.com'], sent_at: row.occurred_at,
        snippet: row.preview, labels: [], has_attachments: false, size_bytes: 10,
        body: 'A wide email', attachments: [],
        body_html: '<table><tr>' + '<td>Newsletter column</td>'.repeat(30) + '</tr></table>'
      }]
    } }));
    await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
    await page.getByRole('grid', { name: 'Messages results' }).getByText(row.title).click();
    const content = page.locator('iframe[title="Message body"]').contentFrame();
    await expect.poll(async () => content.locator('html').evaluate((element) => ({
      overflow: element.scrollWidth > element.clientWidth,
      size: getComputedStyle(element, '::-webkit-scrollbar').height,
      blank: element.clientHeight - Math.ceil(Math.max(element.getBoundingClientRect().height, document.body.scrollHeight)),
      buttons: getComputedStyle(element, '::-webkit-scrollbar-button').display
    }))).toEqual({ overflow: true, size: '8px', blank: 0, buttons: 'none' });
  });
});

test('switching to light ignores the original-colors override for simple mail', async ({ page }) => {
  await page.addInitScript(() => {
    sessionStorage.setItem('msgvault.appearance.override', JSON.stringify({ theme: 'dark' }));
  });
  await page.route('**/api/session', (route) => route.fulfill({ json: {
    auth_mode: 'loopback', https: false, plain_http_warning: false
  } }));
  await page.route('**/api/v1/explore', (route) => route.fulfill({ json: {
    rows: [row], total_count: 1, cache_revision: 'cache-mail-theme', search_provenance: {}
  } }));
  await page.route('**/api/v1/conversations/7**', (route) => route.fulfill({ json: {
    id: 7, anchor_id: 42, has_before: false, has_after: false, total: 1,
    messages: [{
      id: 42, conversation_id: 7, subject: row.title, message_type: 'email',
      from: 'alice@example.com', to: ['bob@example.com'], sent_at: row.occurred_at,
      snippet: row.preview, labels: [], has_attachments: false, size_bytes: 10,
      body: 'Simple reply', body_html: '<p style="color: #112233">Simple reply</p>', attachments: []
    }]
  } }));
  await page.goto(`/?explore=${encodeURIComponent(JSON.stringify({ workspace: 'everything' }))}`);
  await page.getByRole('grid', { name: 'Messages results' }).getByText(row.title).click();
  const frame = page.locator('iframe[title="Message body"]');
  await page.getByRole('button', { name: 'Use original colors' }).click();
  await expect(frame).toHaveCSS('background-color', 'rgb(255, 255, 255)');
  await expect(frame.contentFrame().getByText('Simple reply')).toHaveCSS('color', 'rgb(17, 34, 51)');
  await setKitTheme(page, 'light');
  await expect(page.getByRole('button', { name: 'Use app colors' })).toHaveCount(0);
  await expect(frame).toHaveCSS('background-color', 'rgba(0, 0, 0, 0)');
  await expect(frame.contentFrame().locator('body')).toHaveCSS('background-color', 'rgba(0, 0, 0, 0)');
  const shellText = await page.locator('body').evaluate((element) => getComputedStyle(element).color);
  await expect(frame.contentFrame().locator('body')).toHaveCSS('color', shellText);
});

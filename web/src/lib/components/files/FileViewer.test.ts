import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { appShortcuts } from '@kenn-io/kit-ui';

import { createAPIClient } from '../../api/client';
import type { FileSearchRow } from '../../explore/models';
import AddToTaskDialog from '../tasks/AddToTaskDialog.svelte';
import FileViewer from './FileViewer.svelte';
import { PreviewLoadError } from './preview-bytes';

const originalCreateObjectURL = Object.getOwnPropertyDescriptor(URL, 'createObjectURL');
const originalRevokeObjectURL = Object.getOwnPropertyDescriptor(URL, 'revokeObjectURL');
afterEach(() => {
  if (originalCreateObjectURL) Object.defineProperty(URL, 'createObjectURL', originalCreateObjectURL);
  else Reflect.deleteProperty(URL, 'createObjectURL');
  if (originalRevokeObjectURL) Object.defineProperty(URL, 'revokeObjectURL', originalRevokeObjectURL);
  else Reflect.deleteProperty(URL, 'revokeObjectURL');
});

const { renderPDF } = vi.hoisted(() => ({
  renderPDF: vi.fn(async (_bytes: Uint8Array, host: HTMLElement) => {
    const canvas = document.createElement('canvas');
    canvas.setAttribute('aria-label', 'PDF page 1');
    host.append(canvas);
    return { pages: 1, setZoom: vi.fn(), destroy: vi.fn() };
  })
}));

vi.mock('../tasks/AddToTaskDialog.svelte', { spy: true });

vi.mock('./FileViewer.browser.svelte', () => ({
  MAX_PDF_BYTES: 25 * 1024 * 1024,
  renderPDF
}));

function file(overrides: Partial<FileSearchRow> = {}): FileSearchRow {
  return {
    id: 7,
    key: 'source:1:message:m-11:file:7',
    entry_key: 'source:1:message:m-11',
    message_id: 11,
    conversation_id: 21,
    occurred_at: '2026-07-18T12:00:00Z',
    source_id: 1,
    source_type: 'synthetic',
    source_identifier: 'archive@example.com',
    containing_title: 'Containing item',
    filename: 'preview.png',
    mime_type: 'image/png',
    mime_family: 'image',
    size_bytes: 68,
    content_state: 'unverified',
    content_available: null,
    ...overrides
  };
}

function viewerFetch(metadata: Record<string, unknown>, content = new Uint8Array([137, 80, 78, 71, 13, 10, 26, 10]), contentType = String(metadata.mime_type ?? 'application/octet-stream')) {
  return vi.fn<typeof fetch>(async (input) => {
    const request = input instanceof Request ? input : new Request(input);
    if (new URL(request.url).pathname === '/api/v1/files/7') return Response.json(metadata);
    return new Response(content, { headers: { 'Content-Type': contentType } });
  });
}

describe('FileViewer', () => {
  const createObjectURL = vi.fn(() => 'blob:synthetic-preview');
  const revokeObjectURL = vi.fn();

  beforeEach(() => {
    renderPDF.mockClear();
    createObjectURL.mockClear();
    revokeObjectURL.mockClear();
    Object.defineProperty(URL, 'createObjectURL', { configurable: true, value: createObjectURL });
    Object.defineProperty(URL, 'revokeObjectURL', { configurable: true, value: revokeObjectURL });
  });

  afterEach(() => vi.useRealTimers());

  it('fetches authenticated image bytes in the shell and revokes the preview URL on close', async () => {
    const opener = document.createElement('button');
    document.body.append(opener);
    opener.focus();
    const onClose = vi.fn();
    const fetchFn = viewerFetch({
      id: 7, message_id: 11, conversation_id: 21, filename: 'preview.png', mime_type: 'image/png',
      size_bytes: 68, content_hash: 'a'.repeat(64), content_state: 'local_content', content_available: true
    });
    render(FileViewer, { client: createAPIClient(fetchFn), file: file(), returnFocus: opener, onClose });

    const image = await screen.findByRole('img', { name: 'Preview preview.png' });
    expect(image.getAttribute('src')).toBe('blob:synthetic-preview');
    expect(fetchFn).toHaveBeenCalledTimes(2);
    await fireEvent.click(screen.getByRole('button', { name: 'Close file viewer' }));
    expect(onClose).toHaveBeenCalledOnce();
    await waitFor(() => expect(document.activeElement).toBe(opener));
    expect(revokeObjectURL).toHaveBeenCalledWith('blob:synthetic-preview');
  });

  it('lets Modal own Escape, suspends background shortcuts, and closes idempotently', async () => {
    const opener = document.createElement('button');
    document.body.append(opener);
    opener.focus();
    const onClose = vi.fn();
    const background = vi.fn();
    const unregister = appShortcuts.register('escape', background);
    const view = render(FileViewer, {
      client: createAPIClient(viewerFetch({
        id: 7, message_id: 11, conversation_id: 21, filename: 'preview.png', mime_type: 'image/png',
        size_bytes: 8, content_hash: 'a'.repeat(64), content_state: 'local_content', content_available: true
      })),
      file: file(), returnFocus: opener, onClose
    });
    await screen.findByRole('img');
    expect(appShortcuts.activeScope()).toBe('file-viewer');
    appShortcuts.handleKeydown(new KeyboardEvent('keydown', { key: 'Escape', cancelable: true }));
    expect(background).not.toHaveBeenCalled();

    const escape = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
    const dialog = screen.getByRole('dialog');
    dialog.dispatchEvent(escape);
    dialog.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }));
    expect(escape.defaultPrevented).toBe(true);
    expect(onClose).toHaveBeenCalledOnce();
    await waitFor(() => expect(document.activeElement).toBe(opener));

    view.unmount();
    expect(appShortcuts.activeScope()).toBe('root');
    unregister();
  });

  it('rejects malformed image bytes before creating a URL', async () => {
    const fetchFn = viewerFetch({
      id: 7, message_id: 11, conversation_id: 21, filename: 'fake.png', mime_type: 'image/png',
      size_bytes: 13, content_hash: 'a'.repeat(64), content_state: 'local_content', content_available: true
    }, new TextEncoder().encode('<html></html>'));
    render(FileViewer, { client: createAPIClient(fetchFn), file: file({ filename: 'fake.png' }) });

    expect((await screen.findByRole('alert')).textContent).toMatch(/image preview was rejected/i);
    expect(createObjectURL).not.toHaveBeenCalled();
  });

  it('revokes a decoded image URL exactly once when the browser reports an image error', async () => {
    const fetchFn = viewerFetch({
      id: 7, message_id: 11, conversation_id: 21, filename: 'broken.png', mime_type: 'image/png',
      size_bytes: 8, content_hash: 'a'.repeat(64), content_state: 'local_content', content_available: true
    });
    render(FileViewer, { client: createAPIClient(fetchFn), file: file({ filename: 'broken.png' }) });
    const image = await screen.findByRole('img');

    await fireEvent.error(image);

    expect((await screen.findByRole('alert')).textContent).toMatch(/browser could not decode/i);
    expect(revokeObjectURL).toHaveBeenCalledTimes(1);
  });

  it.each(['application/pdf', 'application/octet-stream', ''])('renders PDF bytes through the application renderer for %s', async (mime_type) => {
    const fetchFn = viewerFetch({
      id: 7, message_id: 11, conversation_id: 21, filename: '.invoice.pdf', mime_type,
      size_bytes: 32, content_hash: 'b'.repeat(64), content_state: 'local_content', content_available: true
    }, new TextEncoder().encode('%PDF-1.4 synthetic'));
    render(FileViewer, {
      client: createAPIClient(fetchFn),
      file: file({ filename: '.invoice.pdf', mime_type, mime_family: 'pdf' })
    });

    expect(await screen.findByRole('region', { name: 'PDF preview .invoice.pdf' })).toBeDefined();
    await waitFor(() => expect(renderPDF).toHaveBeenCalledOnce());
    expect(document.querySelector('iframe, embed, object')).toBeNull();
    await screen.findByText("PDF · 32 B");
  });

  it.each([
    ['missing_blob', "The archive has this file's record, but its bytes are missing."],
    ['metadata_only', "The import saved this file's name and size, not its contents."],
    ['url_only', "This file is a link, and msgvault didn't download it."]
  ] as const)('names %s without fetching content bytes', async (contentState, message) => {
    const fetchFn = viewerFetch({
      id: 7, message_id: 11, conversation_id: 21, filename: 'unavailable.bin', mime_type: '',
      size_bytes: 12, content_state: contentState, content_available: false
    });
    const { container } = render(FileViewer, { client: createAPIClient(fetchFn), file: file({ filename: 'unavailable.bin', mime_type: '', size_bytes: 12, content_state: contentState === 'missing_blob' ? 'unverified' : contentState, content_available: contentState === 'missing_blob' ? null : false }) });
    await waitFor(() => expect(container.querySelector('.kit-empty-state__title')?.textContent).toBe(message));
    expect(fetchFn).toHaveBeenCalledOnce();
    expect(screen.getByRole('button', { name: /Download/ }).hasAttribute('disabled')).toBe(true);
  });

  it('falls back to the attachment ID heading when the filename is empty or whitespace-only', async () => {
    const fetchFn = viewerFetch({
      id: 7, message_id: 11, conversation_id: 21, filename: '   ', mime_type: '',
      size_bytes: 12, content_state: 'missing_blob', content_available: false
    });
    render(FileViewer, {
      client: createAPIClient(fetchFn),
      file: file({ filename: '   ', mime_type: '', size_bytes: 12, content_state: 'unverified', content_available: null })
    });

    expect(await screen.findByRole('dialog', { name: 'View attachment 7' })).toBeDefined();
    expect(screen.getByRole('button', { name: 'Close file viewer' })).toBeDefined();
  });

  it('applies the attachment ID fallback to image alt text, download label, and the saved filename', async () => {
    const fetchFn = viewerFetch({
      id: 7, message_id: 11, conversation_id: 21, filename: '', mime_type: 'image/png',
      size_bytes: 8, content_hash: 'a'.repeat(64), content_state: 'local_content', content_available: true
    });
    render(FileViewer, { client: createAPIClient(fetchFn), file: file({ filename: '' }) });

    expect(await screen.findByRole('dialog', { name: 'View attachment 7' })).toBeDefined();
    expect(await screen.findByRole('img', { name: 'Preview attachment 7' })).toBeDefined();
    const downloadButton = screen.getByRole('button', { name: 'Download attachment 7' });

    let capturedDownload: string | undefined;
    const originalClick = HTMLAnchorElement.prototype.click;
    HTMLAnchorElement.prototype.click = function capture(this: HTMLAnchorElement) {
      capturedDownload = this.download;
    };
    try {
      await fireEvent.click(downloadButton);
      await waitFor(() => expect(capturedDownload).toBe('attachment 7'));
    } finally {
      HTMLAnchorElement.prototype.click = originalClick;
    }
  });

  it('deep links a metadata-only target through the canonical entry key returned by the endpoint', async () => {
    const onOpenItem = vi.fn();
    const onOpenConversation = vi.fn();
    const fetchFn = viewerFetch({
      id: 7, message_id: 11, conversation_id: 21, entry_key: 'source:1:message:m-11',
      filename: 'report.pdf', mime_type: 'application/pdf', size_bytes: 12,
      content_state: 'metadata_only', content_available: false
    });
    render(FileViewer, { client: createAPIClient(fetchFn), file: { id: 7 }, onOpenItem, onOpenConversation });
    await screen.findByText("The import saved this file's name and size, not its contents.");

    await fireEvent.click(screen.getByRole('button', { name: 'Open message' }));
    expect(onOpenItem).toHaveBeenCalledExactlyOnceWith('source:1:message:m-11');

    await fireEvent.click(screen.getByRole('button', { name: 'More file actions' }));
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Open conversation' }));
    expect(onOpenConversation).toHaveBeenCalledExactlyOnceWith('source:1:message:m-11', 11, 21);
    expect(fetchFn).toHaveBeenCalledOnce();
  });

  it('prefers the authoritative metadata entry key over the listing row key', async () => {
    const onOpenItem = vi.fn();
    const fetchFn = viewerFetch({
      id: 7, message_id: 11, conversation_id: 21, entry_key: 'source:1:conversation:21',
      filename: 'photo.png', mime_type: 'image/png', size_bytes: 12,
      content_state: 'metadata_only', content_available: false
    });
    render(FileViewer, {
      client: createAPIClient(fetchFn),
      file: file({ content_state: 'metadata_only', content_available: false }),
      onOpenItem
    });
    await screen.findByText("The import saved this file's name and size, not its contents.");

    await fireEvent.click(screen.getByRole('button', { name: 'Open message' }));
    expect(onOpenItem).toHaveBeenCalledExactlyOnceWith('source:1:conversation:21');
  });

  it('ignores a stale metadata failure after the viewed file changes', async () => {
    let rejectStale: ((cause: Error) => void) | undefined;
    const fetchFn = vi.fn<typeof fetch>((input) => {
      const request = input instanceof Request ? input : new Request(input);
      if (new URL(request.url).pathname === '/api/v1/files/7') {
        return new Promise<Response>((_resolve, reject) => { rejectStale = reject; });
      }
      return Promise.resolve(Response.json({
        id: 8, message_id: 12, conversation_id: 22, filename: 'next.bin', mime_type: '',
        size_bytes: 4, content_state: 'missing_blob', content_available: false
      }));
    });
    const view = render(FileViewer, { client: createAPIClient(fetchFn), file: file() });
    await waitFor(() => expect(rejectStale).toBeDefined());

    await view.rerender({
      file: file({ id: 8, key: 'file:8', filename: 'next.bin', content_state: 'unverified', content_available: null })
    });
    rejectStale!(new TypeError('stale network failure'));

    expect(await screen.findByText("The archive has this file's record, but its bytes are missing.")).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.queryByText('stale network failure')).toBeNull();
  });

  it('keeps unsupported local content to metadata and an explicit download', async () => {
    const fetchFn = viewerFetch({
      id: 7, message_id: 11, conversation_id: 21, filename: 'archive.zip', mime_type: 'application/zip',
      size_bytes: 12, content_hash: 'c'.repeat(64), content_state: 'local_content', content_available: true
    });
    render(FileViewer, {
      client: createAPIClient(fetchFn),
      file: file({ filename: 'archive.zip', mime_type: 'application/zip', mime_family: 'archive' })
    });
    expect(await screen.findByText('No preview for this file type')).toBeDefined();
    expect(screen.getByText('Download it to open in another app.')).toBeDefined();
    expect(screen.getAllByRole('button', { name: /Download/ })).toHaveLength(1);
    expect(screen.queryByRole('button', { name: 'Try again' })).toBeNull();
    expect(fetchFn).toHaveBeenCalledOnce();
  });

  it('downloads by navigating an anchor at the streaming content endpoint without buffering bytes', async () => {
    const fetchFn = viewerFetch({
      id: 7, message_id: 11, conversation_id: 21, filename: 'archive.zip', mime_type: 'application/zip',
      size_bytes: 12, content_hash: 'c'.repeat(64), content_state: 'local_content', content_available: true
    });
    render(FileViewer, {
      client: createAPIClient(fetchFn),
      file: file({ filename: 'archive.zip', mime_type: 'application/zip', mime_family: 'archive' })
    });
    const downloadButton = await screen.findByRole('button', { name: 'Download archive.zip' });
    await waitFor(() => expect(downloadButton.hasAttribute('disabled')).toBe(false));

    let capturedHref: string | undefined;
    let capturedDownload: string | undefined;
    const originalClick = HTMLAnchorElement.prototype.click;
    HTMLAnchorElement.prototype.click = function capture(this: HTMLAnchorElement) {
      capturedHref = this.getAttribute('href') ?? undefined;
      capturedDownload = this.download;
    };
    try {
      await fireEvent.click(downloadButton);
      await waitFor(() => expect(capturedHref).toBe('/api/v1/files/7/content'));
      expect(capturedDownload).toBe('archive.zip');
    } finally {
      HTMLAnchorElement.prototype.click = originalClick;
    }
    expect(fetchFn).toHaveBeenCalledOnce();
  });
});

it('shows context and steps with buttons and arrows', async () => {
  const mime_type = 'application/zip';
  const onStep = vi.fn();
  const view = render(FileViewer, { client: createAPIClient(viewerFetch({ ...file(), content_state: 'local_content', content_available: true, mime_type }, new TextEncoder().encode('Example text'))), file: file({ mime_type, participant_labels: ['Alex Example', 'Jordan Example'] }), position: { index: 2, total: 1038 }, onStep });
  await screen.findByText('3 of 1,038');
  expect(screen.getByText(/Containing item · Alex Example, Jordan Example/)).toBeDefined();
  await fireEvent.click(screen.getByRole('button', { name: 'Next file' }));
  await fireEvent.click(screen.getByRole('button', { name: 'Previous file' }));
  await fireEvent.keyDown(screen.getByRole('region', { name: 'File preview preview.png' }), { key: 'ArrowRight' });
  await fireEvent.keyDown(window, { key: 'ArrowLeft' });
  expect(onStep.mock.calls).toEqual([[1], [-1], [1], [-1]]);

  await view.rerender({ canStepForward: false, notice: 'Could not load more files' });
  expect(screen.getByRole('button', { name: 'Next file' }).hasAttribute('disabled')).toBe(true);
  await fireEvent.keyDown(window, { key: 'ArrowRight' });
  expect(onStep.mock.calls).toEqual([[1], [-1], [1], [-1]]);
  expect(screen.getByRole('alert').textContent).toContain('Could not load more files');
});

it.each([
  { mime_type: 'text/csv', filename: 'table.csv', content: 'Name,Value\nExample,42', tag: 'table', want: 'Example', target: { filename: 'table.csv', mime_type: 'text/csv' } },
  { mime_type: 'text/plain; charset=windows-1252', filename: 'notes.txt', content: new Uint8Array([0x43, 0x61, 0x66, 0xe9]), tag: 'pre', want: 'Café', target: { filename: 'notes.txt', mime_type: 'text/plain; charset=windows-1252' } },
  { mime_type: 'text/tab-separated-values', filename: 'table.tsv', content: 'Name\tValue;Other;More\nExample\t42;73;84\nOther\t1;2;3', tag: 'table', want: 'Example', target: { filename: 'table.tsv', mime_type: 'text/tab-separated-values' } },
  { mime_type: 'application/vnd.ms-excel', filename: 'table.csv', content: 'Name,Value\nExample,42', tag: 'table', want: 'Example', target: { filename: 'table.csv', mime_type: 'application/vnd.ms-excel' } },
  { mime_type: 'application/octet-stream', filename: 'table.tsv', content: 'Name\tValue;Other;More\nExample\t42;73;84\nOther\t1;2;3', tag: 'table', want: 'Example', target: { filename: 'table.tsv', mime_type: 'application/octet-stream' } },
  { mime_type: 'application/x-unknown', filename: 'notes.txt', content: 'Example text', tag: 'pre', want: 'Example', target: { filename: 'notes.txt', mime_type: 'application/x-unknown' } },
])('previews $mime_type from $filename', async ({ mime_type, filename, content, tag, want, target }) => {
  render(FileViewer, { client: createAPIClient(viewerFetch({ ...file(), content_state: 'local_content', content_available: true, mime_type, filename }, (typeof content === 'string' ? new TextEncoder().encode(content) : content))), file: file(target) });
  await waitFor(() => expect(document.querySelector(tag)?.textContent).toContain(want));
  if (filename.endsWith('.tsv')) expect(document.querySelectorAll('th')).toHaveLength(2);
});

it('buffers authenticated audio for seeking and revokes its blob URL on close', async () => {
  const create = vi.fn((_blob: Blob) => 'blob:audio-preview');
  const revoke = vi.fn();
  Object.defineProperty(URL, 'createObjectURL', { configurable: true, value: create });
  Object.defineProperty(URL, 'revokeObjectURL', { configurable: true, value: revoke });
  const audioFile = file({ filename: 'sound.wav', mime_type: 'audio/wav' });
  const fetchFn = viewerFetch({ ...audioFile, content_state: 'local_content', content_available: true });
  render(FileViewer, { client: createAPIClient(fetchFn), file: audioFile });
  await waitFor(() => expect(document.querySelector('audio')?.getAttribute('src')).toBe('blob:audio-preview'));
  expect(fetchFn).toHaveBeenCalledTimes(2);
  expect(create.mock.calls[0]?.[0]).toBeInstanceOf(Blob);
  await fireEvent.click(screen.getByRole('button', { name: 'Close file viewer' }));
  expect(revoke).toHaveBeenCalledExactlyOnceWith('blob:audio-preview');
});

it.each([
  ['scrollable preview', 'text/plain', async () => {
    await screen.findByText('Example text');
    const preview = screen.getByRole('region', { name: 'File preview preview.png' });
    Object.defineProperty(preview, 'scrollWidth', { configurable: true, value: 400 });
    Object.defineProperty(preview, 'clientWidth', { configurable: true, value: 200 });
    return preview;
  }, 'ArrowRight'],
  ['scrollable PDF preview', 'application/pdf', async () => {
    await screen.findByRole('region', { name: 'PDF preview preview.png' });
    const preview = screen.getByRole('region', { name: 'File preview preview.png' });
    Object.defineProperty(preview, 'scrollWidth', { configurable: true, value: 400 });
    Object.defineProperty(preview, 'clientWidth', { configurable: true, value: 200 });
    return preview;
  }, 'ArrowLeft'],
  ['scrollable CSV table preview', 'text/csv', async () => {
    await screen.findByRole('table', { name: 'File contents' });
    const viewport = document.querySelector<HTMLElement>('.kit-table-viewport')!;
    Object.defineProperty(viewport, 'scrollWidth', { configurable: true, value: 600 });
    Object.defineProperty(viewport, 'clientWidth', { configurable: true, value: 200 });
    return screen.getByRole('region', { name: 'File preview preview.png' });
  }, 'ArrowRight'],
  ['audio controls', 'audio/wav', async () => {
    await waitFor(() => expect(document.querySelector('audio')?.getAttribute('src')).toBe('blob:audio-preview'));
    return document.querySelector('audio')!;
  }, 'ArrowRight'],
  ['file actions menu', 'application/zip', async () => {
    await fireEvent.click(screen.getByRole('button', { name: 'More file actions' }));
    const item = await screen.findByRole('menuitem', { name: 'Open conversation' });
    item.focus();
    return item;
  }, 'ArrowLeft'],
] as const)('leaves arrows with %s', async (_name, mime_type, targetElement, key) => {
  const onStep = vi.fn();
  Object.defineProperty(URL, 'createObjectURL', { configurable: true, value: vi.fn(() => 'blob:audio-preview') });
  const target = file({ mime_type });
  const payload = mime_type === 'application/pdf' ? '%PDF-1.4 synthetic' : mime_type === 'text/csv' ? 'a,b\n1,2\n' : 'Example text';
  render(FileViewer, { client: createAPIClient(viewerFetch({ ...target, content_state: 'local_content', content_available: true }, new TextEncoder().encode(payload))), file: target, position: { index: 1, total: 3 }, onStep });
  await fireEvent.keyDown(await targetElement(), { key });
  expect(onStep).not.toHaveBeenCalled();
});

it('reports when text exceeds the preview limit', async () => {
  const extraBytes = 50;
  const content = new Uint8Array(2 * 1024 * 1024 + extraBytes).fill(65);
  render(FileViewer, { client: createAPIClient(viewerFetch({ ...file(), content_state: 'local_content', content_available: true, mime_type: 'text/plain', size_bytes: content.length }, content)), file: file({ mime_type: 'text/plain', size_bytes: content.length }) });
  await waitFor(() => expect(document.querySelector('pre')?.textContent?.length).toBe(2 * 1024 * 1024));
  expect(await screen.findByText('Showing the start of this file.')).toBeDefined();
  expect(screen.queryByRole('alert')).toBeNull();
});
it('keeps Download disabled while availability is unknown', async () => {
  render(FileViewer, { client: createAPIClient(() => new Promise<Response>(() => undefined)), file: file() });
  expect(screen.getByRole('button', { name: 'Download preview.png' }).hasAttribute('disabled')).toBe(true);
  expect(screen.getByText('Loading file…')).toBeDefined();
});

it.each(['bytes only', 'rows and bytes'])('shows CSV limits for %s', async (limit) => {
  const rows = limit === 'rows and bytes' ? Array.from({ length: 205 }, (_, i) => `Row ${i},${i}\n`).join('') : 'Complete,99\n';
  const prefix = 'Name,Amount\n' + rows + 'Partial,';
  const content = new TextEncoder().encode(prefix + 'x'.repeat(2 * 1024 * 1024 - prefix.length - 3) + ',123456');
  const target = file({ filename: 'cut.csv', mime_type: 'text/csv', size_bytes: content.length });
  render(FileViewer, { client: createAPIClient(viewerFetch({ ...target, content_state: 'local_content', content_available: true }, content)), file: target });
  expect(await screen.findByText('Preview stops at the 2 MiB size limit.')).toBeDefined();
  if (limit === 'rows and bytes') {
    expect(screen.getByText('Showing the first 200 rows.')).toBeDefined();
    expect(screen.getAllByRole('row')).toHaveLength(201);
    expect(screen.queryByText('Row 200')).toBeNull();
  } else {
    expect(screen.getByRole('table').textContent).toContain('Complete');
    expect(screen.queryByText('Showing the first 200 rows.')).toBeNull();
  }
});
it('warns when malformed CSV rows could not be read', async () => {
  render(FileViewer, { client: createAPIClient(viewerFetch({ ...file(), content_state: 'local_content', content_available: true, filename: 'malformed.csv', mime_type: 'text/csv' }, new TextEncoder().encode('Name,Amount\nExample,"42\nOther,73'))), file: file({ filename: 'malformed.csv', mime_type: 'text/csv' }) });
  expect(await screen.findByText("Some rows couldn't be read.")).toBeDefined();
});
it.each([
  ['audio/wav', 'recorded'],
  ['application/pdf', 'recorded'],
  ['image/png', 'recorded'],
  ['application/pdf', 'streamed'],
])('offers Download without Try again when %s has a %s size over the preview bound', async (mime_type, sizeSource) => {
  const tooLarge = 25 * 1024 * 1024 + 1;
  const size_bytes = sizeSource === 'recorded' ? tooLarge : 1024;
  const content = sizeSource === 'recorded' ? undefined : new Uint8Array(tooLarge);
  render(FileViewer, { client: createAPIClient(viewerFetch({ ...file(), content_state: 'local_content', content_available: true, mime_type, size_bytes }, content)), file: file({ mime_type, size_bytes }) });
  expect(await screen.findByText('This file is too large to preview.')).toBeDefined();
  expect(screen.getByText('Download it to open in another app.')).toBeDefined();
  expect(screen.queryByRole('button', { name: 'Try again' })).toBeNull();
  expect(screen.getByRole('button', { name: /Download/ }).hasAttribute('disabled')).toBe(false);
});

it('renders short records without expanding them to the header width', async () => {
  const target = file({ filename: 'wide.csv', mime_type: 'text/csv' });
  const content = Array(300).fill('Header').join(',') + '\n' + Array(10).fill('Value').join('\n');
  render(FileViewer, { client: createAPIClient(viewerFetch({ ...target, content_state: 'local_content', content_available: true }, new TextEncoder().encode(content))), file: target });
  await screen.findAllByRole('columnheader');
  expect(screen.getAllByRole('cell')).toHaveLength(10);
});

it('reports when the cell limit omits rows', async () => {
  const target = file({ filename: 'wide.csv', mime_type: 'text/csv' });
  const row = Array(100).fill('x').join(',');
  const content = new TextEncoder().encode(Array(202).fill(row).join('\n'));
  render(FileViewer, { client: createAPIClient(viewerFetch({ ...target, content_state: 'local_content', content_available: true }, content)), file: target });
  expect(await screen.findByText('Preview is limited to 20,000 cells; showing 199 rows.', {}, { timeout: 15000 })).toBeDefined();
  expect(screen.getByText('Preview is limited to 200 rows.')).toBeDefined();
}, 20000);

it.each([
  ['email', false, true],
  ['imessage', true, true],
  ['imessage', false, false],
])('offers filing for %s with Kata ready=%s: %s', async (messageType, ready, offered) => {
  const { KataReadiness, kataReadinessKey } = await import('../../kata/kata-ready.svelte');
  vi.mocked(AddToTaskDialog).mockClear();
  vi.mocked(AddToTaskDialog).mockImplementation(() => ({}));
  const onOpenTaskSettings = vi.fn();
  const client = createAPIClient(async input => {
    const request = input as Request;
    const path = new URL(request.url).pathname;
    if (path === '/api/v1/integrations/kata/status') return Response.json({ state: ready ? 'ready' : 'disabled', project: 'example' });
    if (path === '/api/v1/files/7') return Response.json({ id: 7, message_id: 42, message_type: messageType, conversation_id: 21, entry_key: 'source:1:message:m-42', filename: 'notes.txt', mime_type: 'text/plain', size_bytes: 0, content_state: 'missing_blob', content_available: false });
    return Response.json({ message: 'Unexpected request' }, { status: 404 });
  });
  const readiness = new KataReadiness(client);
  await waitFor(() => expect(ready ? readiness.ready : readiness.absent).toBe(true));
  const view = render(FileViewer, { props: { client, file: file({ filename: 'notes.txt' }), onOpenTaskSettings }, context: new Map([[kataReadinessKey, readiness]]) });
  try {
    await screen.findByText(/bytes are missing/);
    await fireEvent.click(screen.getByRole('button', { name: 'More file actions' }));
    expect(screen.getByRole('menuitem', { name: 'Open conversation' })).toBeDefined();
    const action = screen.queryByRole('menuitem', { name: 'Add to task…' });
    expect(Boolean(action)).toBe(offered);
    if (action) {
      await fireEvent.click(action);
      await waitFor(() => expect(vi.mocked(AddToTaskDialog).mock.calls.at(-1)?.[1]).toMatchObject({
        client, messageId: 42, title: 'Containing item', email: messageType === 'email', onsettings: onOpenTaskSettings
      }));
    }
  } finally { view.unmount(); readiness.dispose(); }
});

it.each([
  ['metadata', 'a network failure', async () => { throw new TypeError('network unreachable'); }, "Couldn't reach the server. Error code: network"],
  ['metadata', 'a storage error', async () => Response.json({ error: 'internal_error', message: 'Failed to open file content' }, { status: 500 }), 'Error code: 500'],
  ['content', 'a server error', async () => Response.json({ message: 'Archive is busy' }, { status: 500 }), 'Error code: 500'],
  ['content', 'a network failure', async () => { throw new TypeError('network unreachable'); }, "Couldn't reach the server. Error code: network"],
])('clears loading and retries a failed %s request after %s', async (request, _name, respond, message) => {
  const target = file({ filename: 'notes.txt', mime_type: 'text/plain' });
  let failed = false;
  const fetchFn = vi.fn<typeof fetch>(async input => {
    const isMetadata = new URL((input as Request).url).pathname === '/api/v1/files/7';
    if (!failed && isMetadata === (request === 'metadata')) {
      failed = true;
      return respond();
    }
    if (isMetadata) return Response.json({ ...target, content_state: 'local_content' });
    return new Response('Synthetic notes', { headers: { 'Content-Type': 'text/plain' } });
  });
  render(FileViewer, { client: createAPIClient(fetchFn), file: target });
  expect(await screen.findByText(message)).toBeDefined();
  expect(screen.queryByText('Loading file…')).toBeNull();
  expect(screen.getByRole('button', { name: /Copy details/ })).toBeDefined();
  await fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
  expect(await screen.findByText('Synthetic notes')).toBeDefined();
});

it('titles a metadata failure with the sentence the server explained', async () => {
  const fetchFn = vi.fn<typeof fetch>(async () => Response.json({ error: 'file_unavailable', message: 'File details are unavailable' }, { status: 503 }));
  render(FileViewer, { client: createAPIClient(fetchFn), file: file() });
  expect(await screen.findByText('Error code: 503')).toBeDefined();
  expect(screen.queryByText("Can't load file")).toBeNull();
});

it('copies why the server refused the file content', async () => {
  const writeText = vi.fn(async (_text: string) => {});
  Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } });
  const target = file({ filename: 'notes.txt', mime_type: 'text/plain' });
  const fetchFn = vi.fn<typeof fetch>(async input => new URL((input as Request).url).pathname === '/api/v1/files/7'
    ? Response.json({ ...target, content_state: 'local_content' })
    : Response.json({ error: 'internal_error', message: 'Failed to open file content' }, { status: 500 }));
  render(FileViewer, { client: createAPIClient(fetchFn), file: target });
  await fireEvent.click(await screen.findByRole('button', { name: /Copy details/ }));
  expect(writeText).toHaveBeenCalledWith("Can't load file\nError code: 500\nFailed to open file content");
  Reflect.deleteProperty(navigator, 'clipboard');
});

it.each([
  ['whose worker failed to load', new PreviewLoadError(), true],
  ['the renderer rejects', new Error('PDF exceeds the 40-page preview limit.'), false],
])('offers Try again only if it can help a PDF %s', async (_name, failure, retryable) => {
  const metadata = { ...file({ filename: 'report.pdf', mime_type: 'application/pdf', mime_family: 'pdf', size_bytes: 18 }), content_state: 'local_content' };
  renderPDF.mockRejectedValueOnce(failure);
  render(FileViewer, { client: createAPIClient(viewerFetch(metadata, new TextEncoder().encode('%PDF-1.4 synthetic'))), file: file(metadata as never) });
  await screen.findByText(retryable ? "Can't load file" : failure.message);
  const retry = screen.queryByRole('button', { name: 'Try again' });
  expect(Boolean(retry)).toBe(retryable);
  if (retry) {
    await fireEvent.click(retry);
    expect(await screen.findByLabelText('PDF page 1')).toBeDefined();
    expect(screen.queryByText("Can't load file")).toBeNull();
  }
});

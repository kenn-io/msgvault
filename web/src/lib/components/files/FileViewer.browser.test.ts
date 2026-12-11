import { beforeEach, describe, expect, it, vi } from 'vitest';

const pdf = vi.hoisted(() => ({
  getDocument: vi.fn(),
  GlobalWorkerOptions: { workerSrc: '' }
}));

vi.mock('pdfjs-dist', () => ({
  getDocument: pdf.getDocument,
  GlobalWorkerOptions: pdf.GlobalWorkerOptions,
  TextLayer: class { render() { return Promise.resolve(); } update() {} cancel() {} },
  PDFWorker: { create: vi.fn(({ port }: { port: unknown }) => ({ port, destroy: vi.fn() })) },
  version: '5.4.296'
}));
vi.mock('pdfjs-dist/build/pdf.worker.min.mjs?url', () => ({ default: '/pdf.worker.min.mjs' }));

import { MAX_PDF_PAGES, renderPDF } from './FileViewer.browser.svelte';
import { PreviewLoadError } from './preview-bytes';

function loadingTask(pages: Array<{ width: number; height: number }>) {
  const destroy = vi.fn(async () => undefined);
  const cleanup = vi.fn();
  const document = {
    numPages: pages.length,
    getPage: vi.fn(async (number: number) => ({
      getViewport: ({ scale }: { scale: number }) => ({ width: pages[number - 1]!.width * scale, height: pages[number - 1]!.height * scale, scale, userUnit: 1 }),
      render: () => ({ cancel: vi.fn(), promise: Promise.resolve() }),
      getTextContent: async () => ({ items: [] }),
      cleanup
    }))
  };
  return { promise: Promise.resolve(document), destroy, cleanup };
}

beforeEach(() => {
  vi.stubGlobal('Worker', class extends EventTarget {
    terminate = vi.fn();
    constructor() {
      super();
      queueMicrotask(() => this.dispatchEvent(new MessageEvent('message')));
    }
  });
});

describe('PDF preview resource bounds', () => {
  beforeEach(() => {
    pdf.getDocument.mockReset();
    vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockReturnValue({} as CanvasRenderingContext2D);
  });

  it('fits a narrow page to the preview width after zooming', async () => {
    const task = loadingTask([{ width: 300, height: 400 }]);
    pdf.getDocument.mockReturnValue(task);
    const host = document.createElement('div');
    Object.defineProperty(host, 'clientWidth', { value: 1200 });
    const handle = await renderPDF(new TextEncoder().encode('%PDF-1.4'), host, new AbortController().signal);
    handle.setZoom(2);
    handle.setZoom(1);
    expect(host.querySelector<HTMLElement>('.pdf-page')!.style.width).toBe('1176px');
    handle.destroy();
  });

  it.each([
    ['one Letter page', 2, [792]],
    // Baseline allocation is 32,596,650 pixels, below the document limit.
    ['40 mixed-size pages', 2, [...Array<number>(39).fill(792), 3200]],
  ] as const)('renders %s within integer canvas budgets at device scale %s', async (_label, deviceScale, heights) => {
    const devicePixelRatio = vi.spyOn(window, 'devicePixelRatio', 'get').mockReturnValue(deviceScale);
    let handle: Awaited<ReturnType<typeof renderPDF>> | undefined;
    try {
      const task = loadingTask(heights.map((height) => ({ width: 612, height })));
      pdf.getDocument.mockReturnValue(task);
      const host = window.document.createElement('div');
      Object.defineProperty(host, 'clientWidth', { value: 1200 });
      handle = await renderPDF(new TextEncoder().encode('%PDF-1.4'), host, new AbortController().signal);
      expect(handle.pages).toBe(heights.length);
      const canvases = [...host.querySelectorAll('canvas')];
      expect(canvases).toHaveLength(heights.length);
      expect(canvases.every((canvas) => canvas.width * canvas.height <= 16_000_000)).toBe(true);
      expect(canvases.reduce((sum, canvas) => sum + canvas.width * canvas.height, 0)).toBeLessThanOrEqual(64_000_000);
    } finally {
      handle?.destroy();
      devicePixelRatio.mockRestore();
    }
  });

  it('destroys a document with too many pages exactly once', async () => {
    const task = loadingTask(Array.from({ length: MAX_PDF_PAGES + 1 }, () => ({ width: 10, height: 10 })));
    pdf.getDocument.mockReturnValue(task);
    const host = document.createElement('div');

    await expect(renderPDF(new TextEncoder().encode('%PDF-1.4'), host, new AbortController().signal))
      .rejects.toThrow(/page preview limit/i);
    expect(task.destroy).toHaveBeenCalledOnce();
    expect(host.childElementCount).toBe(0);
  });

  it('cleans a huge page and an aggregate overflow without retaining canvases', async () => {
    for (const pages of [
      [{ width: 4_001, height: 4_000 }],
      Array.from({ length: 5 }, () => ({ width: 3_500, height: 4_000 }))
    ]) {
      const task = loadingTask(pages);
      pdf.getDocument.mockReturnValue(task);
      const host = document.createElement('div');
      await expect(renderPDF(new TextEncoder().encode('%PDF-1.4'), host, new AbortController().signal))
        .rejects.toThrow(/canvas limit/i);
      expect(task.cleanup).toHaveBeenCalled();
      expect(task.destroy).toHaveBeenCalledOnce();
      expect(host.childElementCount).toBe(0);
    }
  });

  it('returns an idempotent handle that releases all rendered DOM', async () => {
    const task = loadingTask([{ width: 10, height: 10 }]);
    pdf.getDocument.mockReturnValue(task);
    const host = document.createElement('div');
    const handle = await renderPDF(new TextEncoder().encode('%PDF-1.4'), host, new AbortController().signal);
    expect(host.querySelectorAll('canvas')).toHaveLength(1);

    handle.destroy();
    handle.destroy();
    await vi.waitFor(() => expect(task.destroy).toHaveBeenCalledOnce());
    expect(host.childElementCount).toBe(0);
  });

  it('starts a fresh worker after a worker fails to load', async () => {
    // PDF.js remembers a failed worker load for the whole page, so each
    // preview needs its own worker for Retry to recover.
    const workers: Array<EventTarget & { terminate: ReturnType<typeof vi.fn> }> = [];
    let failNext = true;
    vi.stubGlobal('Worker', class extends EventTarget {
      terminate = vi.fn();
      constructor() {
        super();
        workers.push(this);
        const fail = failNext;
        failNext = false;
        queueMicrotask(() => this.dispatchEvent(fail ? new Event('error') : new MessageEvent('message')));
      }
    });
    try {
      pdf.getDocument.mockReturnValue(loadingTask([{ width: 612, height: 792 }]));
      const host = document.createElement('div');
      await expect(renderPDF(new TextEncoder().encode('%PDF-1.4'), host, new AbortController().signal)).rejects.toBeInstanceOf(PreviewLoadError);
      expect(workers[0]!.terminate).toHaveBeenCalled();

      const handle = await renderPDF(new TextEncoder().encode('%PDF-1.4'), host, new AbortController().signal);
      expect(workers).toHaveLength(2);
      expect(pdf.getDocument).toHaveBeenLastCalledWith(expect.objectContaining({ worker: expect.objectContaining({ port: workers[1] }) }));
      handle.destroy();
      await vi.waitFor(() => expect(workers[1]!.terminate).toHaveBeenCalled());
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('leaves worker setup to PDF.js when the browser refuses to create a worker', async () => {
    // PDF.js then falls back to running its worker on the main thread.
    vi.stubGlobal('Worker', class { constructor() { throw new DOMException('Blocked', 'SecurityError'); } });
    try {
      pdf.getDocument.mockReturnValue(loadingTask([{ width: 612, height: 792 }]));
      const handle = await renderPDF(new TextEncoder().encode('%PDF-1.4'), document.createElement('div'), new AbortController().signal);
      expect(pdf.getDocument).toHaveBeenLastCalledWith(expect.objectContaining({ worker: undefined }));
      expect(pdf.GlobalWorkerOptions.workerSrc).toBe('/pdf.worker.min.mjs');
      handle.destroy();
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it('stops a worker that is still loading when the preview is cancelled', async () => {
    const terminate = vi.fn();
    vi.stubGlobal('Worker', class extends EventTarget { terminate = terminate; });
    const controller = new AbortController();
    const pending = renderPDF(new TextEncoder().encode('%PDF-1.4'), document.createElement('div'), controller.signal);
    controller.abort();

    await expect(pending).rejects.toMatchObject({ name: 'AbortError' });
    expect(terminate).toHaveBeenCalled();
    expect(pdf.getDocument).not.toHaveBeenCalled();
  });

  it('cleans a page acquired after aborting an in-flight getPage call', async () => {
    let resolvePage: ((page: ReturnType<typeof pageFixture>) => void) | undefined;
    const page = pageFixture();
    const task = {
      promise: Promise.resolve({
        numPages: 1,
        getPage: vi.fn(() => new Promise<ReturnType<typeof pageFixture>>((resolve) => { resolvePage = resolve; }))
      }),
      destroy: vi.fn(async () => undefined)
    };
    pdf.getDocument.mockReturnValue(task);
    const host = document.createElement('div');
    const controller = new AbortController();
    const pending = renderPDF(new TextEncoder().encode('%PDF-1.4'), host, controller.signal);
    await vi.waitFor(() => expect(resolvePage).toBeDefined());
    controller.abort();
    resolvePage?.(page);

    await expect(pending).rejects.toMatchObject({ name: 'AbortError' });
    expect(page.cleanup).toHaveBeenCalledOnce();
    expect(host.childElementCount).toBe(0);
  });
});

function pageFixture() {
  return {
    getViewport: ({ scale }: { scale: number }) => ({ width: 10, height: 10, scale, userUnit: 1 }),
    render: () => ({ cancel: vi.fn(), promise: Promise.resolve() }),
    getTextContent: async () => ({ items: [] }),
    cleanup: vi.fn()
  };
}

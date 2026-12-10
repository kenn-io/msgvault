/** The element that scrolls the Messages grid's rows: VirtualTable's own box,
 * which holds the grid's <table>. */
export function scrollBoxOf(grid: HTMLElement): HTMLElement {
  const box = grid.parentElement;
  if (!box) throw new Error('the Messages grid is not mounted in its scroll box');
  return box;
}

/** jsdom lays nothing out, so VirtualTable, which windows rows by where its
 * body sits in the scroll box, sees an empty view and never moves its window.
 * Give the box `height` px, put the body below a `header` px header at the
 * box's current scroll position, and send the scroll event a browser would
 * after a scroll, so the table windows as it does on screen. Call it again
 * after setting the box's scrollTop in code. */
export function emulateScrollLayout(grid: HTMLElement, { height = 360, header = 30 } = {}): void {
  const box = scrollBoxOf(grid);
  Object.defineProperty(box, 'clientHeight', { configurable: true, get: () => height });
  const body = (grid as HTMLTableElement).tBodies[0];
  if (!body) throw new Error('the Messages grid has no body');
  body.getBoundingClientRect = () => new DOMRect(0, header - box.scrollTop, 0, 0);
  box.dispatchEvent(new Event('scroll'));
}

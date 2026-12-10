import type { Locator } from '@playwright/test';

/** The Messages grid is the <table> of a kit-ui VirtualTable; the box around
 * it scrolls the rows. */
export function messagesScroller(grid: Locator): Locator {
  return grid.locator('xpath=..');
}

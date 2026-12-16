import { mkdir, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { test, expect, loginToMeetingArchive } from './fixtures/meeting-daemon';

test('an Apple Mail mailbox folder points to its inner mbox file', async ({ page, daemon }, info) => {
  const folder = info.outputPath('Mailbox.mbox');
  await mkdir(folder, { recursive: true });
  await writeFile(join(folder, 'mbox'), 'From sender@example.com Sat Jan  1 00:00:00 2022\nSubject: Example\n\nHello\n');
  await loginToMeetingArchive(page, daemon);
  await page.goto(`${daemon.origin}/?workspace=sources`);
  await page.getByRole('button', { name: 'Add source…' }).click();
  await page.getByLabel('File location').fill(folder);
  await page.getByLabel('Email address').fill('reader@example.com');
  await page.getByRole('button', { name: 'Import', exact: true }).click();
  const notice = page.getByRole('alert');
  await expect(notice).toBeVisible();
  await expect(notice).toContainText(`enter the path to the mbox file inside: ${join(folder, 'mbox')}`);
});

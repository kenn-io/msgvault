import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { expect, it, vi } from 'vitest';
import { createCaptureClient } from '../../telemetry/capture.test-support';
import PromoNotice from './PromoNotice.svelte';

const claimed = () => Promise.resolve(Response.json({ text: 'Join the beta:', url: 'https://example.com/?utm_source=app#beta' }));

function setup(respond: () => Promise<Response>) {
  const events: { event: string }[] = [];
  const fetch = vi.fn(respond);
  render(PromoNotice, { client: createCaptureClient(fetch, events) });
  return { fetch, count: (name: string) => events.filter(({ event }) => event === name).length };
}

it('shows the claimed notice until it is dismissed', async () => {
  const { count } = setup(claimed);
  const link = await screen.findByRole('link');
  expect(link.getAttribute('href')).toBe('https://example.com/?utm_source=app#beta');
  expect(link.textContent?.trim()).toBe('https://example.com/#beta');
  await waitFor(() => expect(count('beta_notice_shown')).toBe(1));

  await fireEvent.click(screen.getByRole('button', { name: 'Dismiss' }));
  expect(screen.queryByRole('link')).toBeNull();
});

it('counts clicks and middle clicks but not right clicks', async () => {
  const { count } = setup(claimed);
  const link = await screen.findByRole('link');
  link.dispatchEvent(new MouseEvent('auxclick', { button: 2 }));
  link.dispatchEvent(new MouseEvent('click', { bubbles: true }));
  link.dispatchEvent(new MouseEvent('auxclick', { button: 1 }));
  await waitFor(() => expect(count('beta_notice_clicked')).toBe(2));
});

it.each([
  ['it was already seen', () => Promise.resolve(new Response(null, { status: 204 }))],
  ['the reply has no link', () => Promise.resolve(Response.json({ text: 'Join the beta:' }))],
  ['the request fails', () => Promise.reject(new TypeError('offline'))]
])('shows nothing when %s', async (_name, respond) => {
  const { fetch, count } = setup(respond);
  await waitFor(() => expect(fetch).toHaveBeenCalledOnce());
  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(screen.queryByRole('link')).toBeNull();
  expect(count('beta_notice_shown')).toBe(0);
});

it('waits for a background tab to become visible', async () => {
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');
  const { fetch } = setup(claimed);
  expect(fetch).not.toHaveBeenCalled();

  visibility.mockReturnValue('visible');
  document.dispatchEvent(new Event('visibilitychange'));
  document.dispatchEvent(new Event('visibilitychange'));
  await screen.findByRole('link');
  expect(fetch).toHaveBeenCalledOnce();
  visibility.mockRestore();
});

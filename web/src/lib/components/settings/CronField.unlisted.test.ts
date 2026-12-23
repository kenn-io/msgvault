import { fireEvent, render, screen } from '@testing-library/svelte';
import { afterAll, beforeAll, describe, expect, it, vi } from 'vitest';

import CronField from './CronField.svelte';
import { openTypeahead } from '../../../test/kit-ui';

describe('CronField in a browser that cannot list time zones', () => {
  const supportedValuesOf = Object.getOwnPropertyDescriptor(Intl, 'supportedValuesOf')!;
  beforeAll(() => {
    Object.defineProperty(Intl, 'supportedValuesOf', { value: undefined, configurable: true });
  });
  afterAll(() => {
    Object.defineProperty(Intl, 'supportedValuesOf', supportedValuesOf);
  });

  it('asks for a full zone name and stores it, with spaces as underscores', async () => {
    const oninput = vi.fn();
    render(CronField, { value: '0 3 * * *', label: 'Schedule', oninput });

    const search = await openTypeahead('Time zone');
    const hint = document.getElementById(search.getAttribute('aria-describedby') ?? '');
    expect(hint?.textContent).toBe('Type a full zone name, like Asia/Tokyo');
    await fireEvent.input(search, { target: { value: 'America/New York' } });
    await fireEvent.mouseDown(await screen.findByRole('option', { name: 'Use "America/New York"' }));
    expect(oninput).toHaveBeenLastCalledWith('CRON_TZ=America/New_York 0 3 * * *');
  });

  // Node, like older browsers, renames Asia/Kolkata to Asia/Calcutta.
  it.each([
    ['', 'utc', 'UTC'],
    ['', 'asia/tokyo', 'Asia/Tokyo'],
    ['Asia/Tokyo', 'asia/tokyo', 'Asia/Tokyo'],
    ['Asia/Kolkata', 'asia/kolkata', 'Asia/Kolkata'],
    ['asia/kolkata', 'Asia/Kolkata', 'Asia/Kolkata'],
  ])('with zone "%s", Enter after typing "%s" stores %s', async (current, typed, stored) => {
    const oninput = vi.fn();
    const value = current === '' ? '0 3 * * *' : `CRON_TZ=${current} 0 3 * * *`;
    render(CronField, { value, label: 'Schedule', oninput });

    const search = await openTypeahead('Time zone');
    await fireEvent.input(search, { target: { value: typed } });
    await fireEvent.keyDown(search, { key: 'Enter' });
    expect(oninput).toHaveBeenLastCalledWith(`CRON_TZ=${stored} 0 3 * * *`);
  });
});

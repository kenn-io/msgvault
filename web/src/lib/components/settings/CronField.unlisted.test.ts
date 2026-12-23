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

  it('takes a listed zone typed in another case as that zone', async () => {
    const oninput = vi.fn();
    render(CronField, { value: '0 3 * * *', label: 'Schedule', oninput });

    const search = await openTypeahead('Time zone');
    await fireEvent.input(search, { target: { value: 'utc' } });
    await fireEvent.keyDown(search, { key: 'Enter' });
    expect(oninput).toHaveBeenLastCalledWith('CRON_TZ=UTC 0 3 * * *');
  });
});

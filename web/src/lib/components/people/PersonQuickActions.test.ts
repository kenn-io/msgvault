import { fireEvent, render, screen } from '@testing-library/svelte';
import { expect, it, vi } from 'vitest';
import PersonQuickActions from './PersonQuickActions.svelte';

it('opens a single route and a chosen phone number', async () => {
  const open = vi.fn();
  render(PersonQuickActions, { name: 'Alice', routes: { call: [{ label: '111 ext. 1', href: 'tel:111;ext=1' }, { label: '111 ext. 2', href: 'tel:111;ext=2' }], message: [{ label: '111', href: 'sms:111' }], email: [] }, open });
  await fireEvent.click(screen.getByRole('button', { name: 'Message Alice' }));
  expect(open).toHaveBeenCalledWith('sms:111');
  await fireEvent.click(screen.getByRole('button', { name: 'Call Alice, choose a number' }));
  await fireEvent.click(screen.getByRole('menuitem', { name: '111 ext. 2' }));
  expect(open).toHaveBeenCalledWith('tel:111;ext=2');
});

it('omits the group when no contact route is usable', () => {
  render(PersonQuickActions, { name: 'Alice', routes: { call: [], message: [], email: [] } });
  expect(screen.queryByRole('group', { name: 'Quick actions' })).toBeNull();
});

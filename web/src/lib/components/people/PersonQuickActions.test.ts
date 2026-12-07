import { fireEvent, render, screen } from '@testing-library/svelte';
import { expect, it, vi } from 'vitest';
import PersonQuickActions from './PersonQuickActions.svelte';

it('opens a single contact route', async () => {
  const open = vi.fn();
  render(PersonQuickActions, { name: 'Alice', routes: { call: [{ label: '555 010 2030', href: 'tel:5550102030' }], message: [], email: [] }, open });
  await fireEvent.click(screen.getByRole('button', { name: 'Call Alice' }));
  expect(open).toHaveBeenCalledWith('tel:5550102030');
});

it('opens the chosen phone or email address', async () => {
  const open = vi.fn();
  render(PersonQuickActions, { name: 'Alice', routes: { call: [{ label: 'First', href: 'tel:111' }, { label: 'Second', href: 'tel:222' }], message: [], email: [{ label: 'One', href: 'mailto:one@example.com' }, { label: 'Two', href: 'mailto:two@example.com' }] }, open });
  await fireEvent.click(screen.getByRole('button', { name: 'Call Alice, choose a number' }));
  await fireEvent.click(screen.getByRole('menuitem', { name: 'Second' }));
  expect(open).toHaveBeenCalledWith('tel:222');
  await fireEvent.click(screen.getByRole('button', { name: 'Email Alice, choose an address' }));
  await fireEvent.click(screen.getByRole('menuitem', { name: 'Two' }));
  expect(open).toHaveBeenCalledWith('mailto:two@example.com');
});

it('omits the group when no contact route is usable', () => {
  render(PersonQuickActions, { name: 'Alice', routes: { call: [], message: [], email: [] } });
  expect(screen.queryByRole('group', { name: 'Quick actions' })).toBeNull();
});

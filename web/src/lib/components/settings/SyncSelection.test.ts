import { fireEvent, render, screen } from '@testing-library/svelte';
import { describe, expect, it, vi } from 'vitest';
import SyncSelection, { modeOf, toggled } from './SyncSelection.svelte';

const items = [
  { key: 'user11', title: 'Ada Example', group: 'people' },
  { key: 'chat22', title: 'Book club', group: 'groups' },
];
const groups = [
  { id: 'people', title: 'People' },
  { id: 'groups', title: 'Groups' },
];

function setup(included: string[], excluded: string[], allowOnly = true) {
  const onchange = vi.fn();
  const onblock = vi.fn();
  render(SyncSelection, { noun: 'chats', items, groups, included, excluded, allowOnly, onchange, onblock });
  return { onchange, onblock };
}

async function row(name: string): Promise<HTMLElement> {
  await fireEvent.click(screen.getByRole('button', { name: /Choose/ }));
  const buttons = await screen.findAllByRole('button', { name: new RegExp(name) });
  const found = buttons.find((button) => button.hasAttribute('aria-pressed'));
  if (!found) throw new Error(`No row ${name}`);
  return found;
}

describe('Sync selection', () => {
  it('reads the mode from the saved include list', () => {
    expect(modeOf([])).toBe('except');
    expect(modeOf(['chat22'])).toBe('only');
    expect(toggled(['a'], 'b')).toEqual(['a', 'b']);
    expect(toggled(['a', 'b'], 'a')).toEqual(['b']);
  });

  it('summarizes all chats when nothing is skipped', () => {
    setup([], []);
    expect(screen.getByText('All chats')).toBeTruthy();
    expect(screen.getByRole('radio', { name: 'All chats except selected' })).toHaveProperty('checked', true);
  });

  it('writes checked chats as exceptions in the default mode', async () => {
    const { onchange } = setup([], ['user11']);
    expect(screen.getByText('All chats except')).toBeTruthy();
    expect(screen.getByText('Ada Example')).toBeTruthy();
    await row('Ada Example');
    expect(screen.getByRole('button', { name: /Ada Example.*not synced/ })).toBeTruthy();
    const book = screen.getAllByRole('button', { name: /Book club/ }).find((button) => button.hasAttribute('aria-pressed'));
    expect(book?.getAttribute('aria-pressed')).toBe('false');
    await fireEvent.click(book!);
    expect(onchange).toHaveBeenLastCalledWith([], ['user11', 'chat22']);
  });

  it('writes checked chats as the include list in only mode', async () => {
    const { onchange } = setup(['chat22'], []);
    expect(screen.getByText('Only these chats')).toBeTruthy();
    await fireEvent.click(await row('Ada Example'));
    expect(onchange).toHaveBeenLastCalledWith(['chat22', 'user11'], []);
  });

  it('shows the include list without excluded keys when a hand edit set both lists', () => {
    const { onblock } = setup(['chat22', 'user11'], ['user11']);
    expect(screen.getByText('Only these chats')).toBeTruthy();
    expect(screen.getByText('Book club')).toBeTruthy();
    expect(screen.queryByText('Ada Example')).toBeNull();
    expect(onblock).toHaveBeenLastCalledWith(undefined);
  });

  it('warns about a saved selection that syncs nothing but does not block Save', () => {
    const { onblock } = setup(['chat22'], ['chat22']);
    expect(screen.getByRole('alert').textContent).toContain('Choose at least one');
    expect(onblock).toHaveBeenLastCalledWith(undefined);
  });

  it('clears the selection when the mode changes', async () => {
    const { onchange, onblock } = setup([], ['user11']);
    await fireEvent.click(screen.getByRole('radio', { name: 'Only selected chats' }));
    expect(onchange).toHaveBeenLastCalledWith([], []);
    expect(onblock).toHaveBeenLastCalledWith('Choose at least one of the chats to sync.');
    expect(screen.getByRole('alert').textContent).toContain('Choose at least one');
  });

  it('keeps the chosen mode when the picker mounts again', () => {
    const onblock = vi.fn();
    render(SyncSelection, { noun: 'chats', items, groups, included: [], excluded: [], mode: 'only', onchange: vi.fn(), onblock });
    expect(screen.getByRole('radio', { name: 'Only selected chats' })).toHaveProperty('checked', true);
    expect(onblock).toHaveBeenLastCalledWith('Choose at least one of the chats to sync.');
  });

  it('shows a key listed twice once', () => {
    setup(['chat22', 'chat22'], []);
    expect(screen.getAllByText('Book club')).toHaveLength(1);
  });

  it('hides the mode for sources that can only skip items', () => {
    setup([], ['user11'], false);
    expect(screen.queryByRole('radio')).toBeNull();
    expect(screen.getByRole('button', { name: /Choose exceptions/ })).toBeTruthy();
  });
});

import { expect, it } from 'vitest';
import { layoutCategory } from './layout';
import type { SettingState, SettingGroupState } from './catalog';

it('keeps the Sources section description', () => {
  const settings = [{ key: 'sync.archive_remote_images', group: 'sources', section: 'email', kind: 'boolean' }] as SettingState[];
  const groups = [{ id: 'sources', label: 'Sources', description: '', sections: [{ id: 'email', label: 'Email', description: 'Senders can see when images load.' }] }] as SettingGroupState[];
  expect(layoutCategory('sources', settings, groups).blocks).toContainEqual({
    title: 'Email', description: 'Senders can see when images load.', rows: ['sync.archive_remote_images'],
  });
});

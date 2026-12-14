import { describe, expect, it } from 'vitest';

import { cardPreview, cardTitle, isOpaqueLabel, namedPeople } from './conversation-card';

const match = { strongest_excerpt: '' } as never;

describe('conversation-card', () => {
  it('treats bridge identifiers as opaque and keeps phone numbers', () => {
    expect(isOpaqueLabel('+EAA=')).toBe(true);
    expect(isOpaqueLabel('+CgAQ9Y/e0gY=')).toBe(true);
    expect(isOpaqueLabel('Me')).toBe(true);
    expect(isOpaqueLabel('+33 6 12 34 56 78')).toBe(false);
    expect(isOpaqueLabel('Bertille')).toBe(false);
  });

  it('names a chat by its people when its title says nothing', () => {
    const row = { title: 'Conversation', participant_labels: ['+EAA=', 'Alice Martin', 'Me'], source_identifier: '+33' };
    expect(namedPeople(row)).toEqual(['Alice Martin']);
    expect(cardTitle(row)).toBe('Alice Martin');
    expect(cardTitle({ ...row, title: 'La secte' })).toBe('La secte');
    expect(cardTitle({ ...row, title: '+CgAQ9Y/e0gY=', participant_labels: ['+CgAQ9Y/e0gY='] })).toBe('+CgAQ9Y/e0gY=');
    expect(cardTitle({ ...row, participant_labels: ['Alice Martin', 'Sam Rivera'], counterpart_label: 'Alice Martin' }))
      .toBe('Alice Martin');
    expect(cardTitle({ ...row, counterpart_label: '' })).toBe('Alice Martin');
  });

  it('does not borrow the owner for a direct chat whose counterpart is only opaque', () => {
    const row = { title: 'Conversation', participant_labels: ['Owner Name', '+EAA='], source_identifier: '+33', conversation_type: 'direct_chat' };
    expect(cardTitle({ ...row, counterpart_label: '+EAA=' })).toBe('Conversation');
  });

  it('does not guess the counterpart of a direct chat when the owner is unknown', () => {
    const row = { title: 'Conversation', participant_labels: ['Owner', 'Bob'], source_identifier: '+33', conversation_type: 'direct_chat', counterpart_label: '' };
    expect(cardTitle(row)).toBe('Conversation');
  });

  it('titles unnamed groups by their people, so groups sharing a member stay apart', () => {
    const base = { title: 'Conversation', source_identifier: '+33', counterpart_label: 'Alice Martin', conversation_type: 'group_chat' };
    const trip = cardTitle({ ...base, participant_labels: ['Alice Martin', 'Sam Rivera', 'Me'] });
    const work = cardTitle({ ...base, participant_labels: ['Alice Martin', 'Cleo Park', '+EAA='] });
    expect(trip).toBe('Alice Martin, Sam Rivera');
    expect(work).toBe('Alice Martin, Cleo Park');
    expect(cardTitle({ ...base, conversation_type: 'direct_chat', participant_labels: ['Alice Martin', 'Sam Rivera'] })).toBe('Alice Martin');
    expect(cardTitle({ ...base, participant_labels: ['+EAA='] })).toBe('Alice Martin');
  });

  it('shows who spoke last only in groups', () => {
    const row = { preview: 'See you \ufffc at\n noon', sender_label: 'Alice', conversation_type: 'direct_chat', match };
    expect(cardPreview(row)).toBe('See you at noon');
    expect(cardPreview({ ...row, conversation_type: 'group_chat' })).toBe('Alice: See you at noon');
    expect(cardPreview({ ...row, conversation_type: 'group_chat', sender_label: '+EAA=' })).toBe('See you at noon');
    const searched = { ...row, conversation_type: 'group_chat', match: { strongest_excerpt: 'an older  hit' } as never };
    expect(cardPreview(searched)).toBe('an older hit');
    expect(cardPreview({ ...searched, match })).toBe('Alice: See you at noon');
    expect(cardPreview({ ...row, conversation_type: 'channel', preview: 'Second', sender_label: 'Bob' })).toBe('Bob: Second');
  });
});

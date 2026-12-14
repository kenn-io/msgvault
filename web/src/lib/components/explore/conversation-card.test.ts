import { describe, expect, it } from 'vitest';

import { sourceTypeLabel } from '../../sources/labels';
import { cardMeta, cardPreview, cardTime, cardTitle, channelLabel, isGroupConversation, isOpaqueLabel, namedPeople } from './conversation-card';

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

  it('titles unnamed groups by their people, so groups sharing a member stay apart', () => {
    const base = { title: 'Conversation', source_identifier: '+33', counterpart_label: 'Alice Martin', conversation_type: 'group_chat' };
    const trip = cardTitle({ ...base, participant_labels: ['Alice Martin', 'Sam Rivera', 'Me'] });
    const work = cardTitle({ ...base, participant_labels: ['Alice Martin', 'Cleo Park', '+EAA='] });
    expect(trip).toBe('Alice Martin, Sam Rivera');
    expect(work).toBe('Alice Martin, Cleo Park');
    expect(cardTitle({ ...base, conversation_type: 'direct_chat', participant_labels: ['Alice Martin', 'Sam Rivera'] })).toBe('Alice Martin');
    expect(cardTitle({ ...base, participant_labels: ['+EAA='] })).toBe('Alice Martin');
  });

  it('names the channel a reader knows', () => {
    expect(channelLabel({ kind: 'conversation', message_type: 'whatsapp', source_type: 'whatsapp' })).toBe('WhatsApp');
    expect(channelLabel({ kind: 'email', message_type: 'email', source_type: 'gmail' })).toBe('Mail');
    expect(channelLabel({ kind: 'event', message_type: 'calendar_event', source_type: 'imap' })).toBe('Calendar');
    expect(channelLabel({ kind: 'conversation', message_type: 'other', source_type: 'teams' })).toBe('Teams');
    expect(channelLabel({ kind: 'conversation', message_type: 'other', source_type: 'apple_messages' })).toBe('Apple Messages');
    expect(channelLabel({ kind: 'conversation', message_type: 'other', source_type: '' })).toBe('Message');
    expect(channelLabel({ kind: 'conversation', message_type: 'sms', source_type: 'synctech_sms' })).toBe('SMS');
    expect(channelLabel({ kind: 'conversation', message_type: 'imessage', source_type: 'apple_messages' })).toBe('iMessage');
    expect(channelLabel({ kind: 'conversation', message_type: 'meeting_transcript', source_type: 'granola' })).toBe('Meeting');
    // Names that sourceTypeLabel already holds come from it, even through a bridge.
    expect(channelLabel({ kind: 'conversation', message_type: 'signal', source_type: 'beeper' })).toBe(sourceTypeLabel('signal'));
    expect(channelLabel({ kind: 'conversation', message_type: 'matrix', source_type: 'beeper' })).toBe('Matrix');
    expect(channelLabel({ kind: 'conversation', message_type: 'discord', source_type: 'beeper' })).toBe('Discord');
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

  it('counts members of groups and messages of threads', () => {
    const base = { kind: 'conversation', message_type: 'whatsapp', source_type: 'whatsapp' };
    expect(cardMeta({ ...base, conversation_type: 'group_chat', message_count: 2550, participant_labels: ['a', 'b', 'c'] }))
      .toBe(`WhatsApp · 3 members · ${(2550).toLocaleString()} messages`);
    expect(cardMeta({ ...base, conversation_type: 'direct_chat', message_count: 1, participant_labels: ['a', 'b'] })).toBe('WhatsApp');
  });

  it('treats group chats and channels as groups', () => {
    expect(isGroupConversation('group_chat')).toBe(true);
    expect(isGroupConversation('channel')).toBe(true);
    expect(isGroupConversation('direct_chat')).toBe(false);
    expect(isGroupConversation(undefined)).toBe(false);
  });

  it('shortens the time as it gets older', () => {
    const now = new Date(2026, 11, 12, 18, 0);
    expect(cardTime(new Date(2026, 11, 12, 9, 5).toISOString(), now)).toMatch(/9|09/);
    expect(cardTime(new Date(2026, 11, 9, 9, 5).toISOString(), now)).not.toMatch(/2026/);
    expect(cardTime(new Date(2025, 2, 1).toISOString(), now)).toMatch(/2025/);
  });

  it('gives a future date its date, not the time of day', () => {
    const now = new Date(2026, 11, 12, 18, 0);
    expect(cardTime(new Date(2099, 3, 1, 12, 0).toISOString(), now)).toMatch(/2099/);
    expect(cardTime(new Date(2026, 11, 13, 9, 0).toISOString(), now)).toMatch(/Dec/);
    expect(cardTime(new Date(2026, 11, 12, 23, 0).toISOString(), now)).toMatch(/11/);
  });
});

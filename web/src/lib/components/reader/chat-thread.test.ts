import { describe, expect, it } from 'vitest';

import { chatBody, chatRuns, chatStyle, dayLabel, isChatMessageType, isEmojiOnly, linkify, mediaKind, splitSender } from './chat-thread';

describe('chat-thread', () => {
  it('reads WhatsApp, iMessage and SMS as chats, and mail as mail', () => {
    expect(isChatMessageType('whatsapp')).toBe(true);
    expect(isChatMessageType('sms')).toBe(true);
    expect(isChatMessageType('email')).toBe(false);
    expect(isChatMessageType(undefined)).toBe(false);
    expect(chatStyle([{ messageType: 'imessage' }, { messageType: 'imessage' }, { messageType: 'sms' }])).toBe('imessage');
    expect(chatStyle([{ messageType: 'matrix' }])).toBe('chat');
  });

  it('turns bridge placeholders into a caption, a forwarded flag and a missing tile', () => {
    expect(chatBody('[video] ↷ Forwarded\n\n', true)).toEqual({ text: '', forwarded: true, placeholder: undefined });
    expect(chatBody('[video] Vue depuis le pont !', false)).toEqual({
      text: 'Vue depuis le pont !', forwarded: false, placeholder: { mediaType: 'video', filename: '' },
    });
    expect(chatBody('[file: agenda.pdf]', false).placeholder).toEqual({ mediaType: 'document', filename: 'agenda.pdf' });
    expect(chatBody('￼', true).text).toBe('');
    expect(chatBody('[🤣] not a placeholder', false)).toEqual({ text: '[🤣] not a placeholder', forwarded: false, placeholder: undefined });
  });

  it('shows up to three emoji alone as large emoji', () => {
    expect(isEmojiOnly('😂😂😂')).toBe(true);
    expect(isEmojiOnly('👍🏽')).toBe(true);
    expect(isEmojiOnly('😂😂😂😂')).toBe(false);
    expect(isEmojiOnly('ok 👍')).toBe(false);
    expect(isEmojiOnly('12')).toBe(false);
  });

  it('links http URLs and leaves trailing punctuation as text', () => {
    expect(linkify('see https://example.com/a, then (https://x.org/b_(c))')).toEqual([
      { text: 'see ' },
      { text: 'https://example.com/a', href: 'https://example.com/a' },
      { text: ', then (' },
      { text: 'https://x.org/b_(c))', href: 'https://x.org/b_(c))' },
    ]);
  });

  it('splits by local day, then into runs of one sender without long pauses', () => {
    const at = (h: number, m = 0) => new Date(2026, 10, 14, h, m).toISOString();
    const days = chatRuns([
      { sentAt: at(9), sender: 'Ana', fromMe: false },
      { sentAt: at(9, 5), sender: 'Ana', fromMe: false },
      { sentAt: at(9, 6), sender: 'You', fromMe: true },
      { sentAt: at(11), sender: 'You', fromMe: true },
      { sentAt: new Date(2026, 10, 15, 8).toISOString(), sender: 'Ana', fromMe: false },
    ], new Date(2026, 10, 15, 12));
    expect(days.map((day) => day.label)).toEqual(['Yesterday', 'Today']);
    expect(days[0].runs.map((run) => run.messages.length)).toEqual([2, 1, 1]);
    expect(days[0].runs.map((run) => run.fromMe)).toEqual([false, true, true]);
  });

  it('names older days with their date', () => {
    expect(dayLabel(new Date(2025, 0, 3), new Date(2026, 10, 15))).toContain('2025');
  });

  it('separates a sender name from its address', () => {
    expect(splitSender('Claire <+33600000000>')).toEqual({ name: 'Claire', address: '+33600000000' });
    expect(splitSender('Chat sender')).toEqual({ name: 'Chat sender', address: '' });
  });

  it('derives the media kind from the MIME type', () => {
    expect(mediaKind('image/jpeg')).toBe('image');
    expect(mediaKind('image/gif')).toBe('gif');
    expect(mediaKind('video/mp4')).toBe('video');
    expect(mediaKind('audio/ogg')).toBe('audio');
    expect(mediaKind('application/pdf')).toBe('document');
    expect(mediaKind('')).toBeUndefined();
  });
});

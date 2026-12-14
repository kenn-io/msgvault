import { describe, expect, it } from 'vitest';

import { bubbleText, chatRuns, dayLabel, linkify, splitSender } from './chat-thread';

describe('chat-thread', () => {
  it('shows message text as written, dropping only iMessage attachment markers', () => {
    expect(bubbleText('[video] is the tag I use', 'imessage')).toBe('[video] is the tag I use');
    expect(bubbleText('[file: agenda.pdf] ↷ Forwarded', 'imessage')).toBe('[file: agenda.pdf] ↷ Forwarded');
    expect(bubbleText('\ufffc', 'imessage')).toBe('');
    expect(bubbleText('\ufffchello', 'imessage')).toBe('hello');
    expect(bubbleText('  indented\nline  ', 'imessage')).toBe('  indented\nline  ');
    expect(bubbleText('\ufffc  \ufffc', 'imessage')).toBe('  ');
  });

  it.each(['whatsapp', 'sms', undefined])('keeps U+FFFC in %s text', (type) => {
    expect(bubbleText('a\ufffcb', type)).toBe('a\ufffcb');
  });

  it('links http URLs and leaves unsupported addresses as text', () => {
    expect(linkify('(see https://x.org/b_(c)) mailto:a@b.co, ftp://x.org/f, www.x.org')).toEqual([
      { text: '(see ' },
      { text: 'https://x.org/b_(c)', href: 'https://x.org/b_(c)' },
      { text: ') mailto:a@b.co, ftp://x.org/f, www.x.org' },
    ]);
  });

  it('splits by local day and sender identity', () => {
    const at = (day: number, minute: number) => new Date(2026, 10, day, 9, minute).toISOString();
    const days = chatRuns([
      { sentAt: at(14, 0), sender: 'Ana', fromMe: false },
      { sentAt: at(14, 1), sender: 'Ana', fromMe: false },
      { sentAt: at(14, 2), sender: 'You', fromMe: true },
      { sentAt: at(14, 3), sender: 'You', fromMe: true },
      { sentAt: at(15, 0), sender: 'Sam', senderParticipantID: 1, fromMe: false },
      { sentAt: at(15, 1), sender: 'Sam', senderParticipantID: 2, fromMe: false },
      { sentAt: at(15, 2), sender: 'Sam', senderParticipantID: 2, fromMe: false },
      { sentAt: at(15, 3), sender: 'Sam', fromMe: false },
      { sentAt: at(15, 4), sender: 'Sam', fromMe: false },
    ]);
    expect(days).toHaveLength(2);
    expect(days[0].runs.map((run) => run.messages.length)).toEqual([2, 2]);
    expect(days[0].runs.map((run) => run.fromMe)).toEqual([false, true]);
    expect(days[1].runs.map((run) => run.messages.length)).toEqual([1, 2, 2]);
  });

  it('labels each day with its date', () => {
    const label = dayLabel(new Date(2025, 0, 3));
    expect(label).toBe(new Date(2025, 0, 3).toLocaleDateString([], { weekday: 'short', day: 'numeric', month: 'long', year: 'numeric' }));
  });

  it('separates a sender name from its address', () => {
    expect(splitSender('Claire <+33600000000>')).toEqual({ name: 'Claire', address: '+33600000000' });
    expect(splitSender('Chat sender')).toEqual({ name: 'Chat sender', address: '' });
  });
});

import { describe, expect, it } from 'vitest';

import { bubbleText, chatRuns, dayLabel, linkify, splitSender } from './chat-thread';

describe('chat-thread', () => {
  it('shows message text as written, dropping only iMessage attachment markers', () => {
    expect(bubbleText('[video] is the tag I use')).toBe('[video] is the tag I use');
    expect(bubbleText('[file: agenda.pdf] ↷ Forwarded')).toBe('[file: agenda.pdf] ↷ Forwarded');
    expect(bubbleText('\ufffc')).toBe('');
    expect(bubbleText('\ufffchello')).toBe('hello');
    expect(bubbleText('  indented\nline  ')).toBe('  indented\nline  ');
    expect(bubbleText('\ufffc  \ufffc')).toBe('  ');
  });

  it('keeps a closing bracket inside the link only when the link opened it', () => {
    expect(linkify('(see https://x.org/b_(c))')).toEqual([
      { text: '(see ' },
      { text: 'https://x.org/b_(c)', href: 'https://x.org/b_(c)' },
      { text: ')' },
    ]);
    expect(linkify('[https://x.org/a]')[1]).toEqual({ text: 'https://x.org/a', href: 'https://x.org/a' });
    expect(linkify('https://x.org/a_[1]!')[0]).toEqual({ text: 'https://x.org/a_[1]', href: 'https://x.org/a_[1]' });
  });

  it('links only http URLs, and leaves an unopened closing brace as text', () => {
    expect(linkify('{https://x.org/a} mailto:a@b.co, ftp://x.org/f, www.x.org')).toEqual([
      { text: '{' },
      { text: 'https://x.org/a', href: 'https://x.org/a' },
      { text: '} mailto:a@b.co, ftp://x.org/f, www.x.org' },
    ]);
  });

  it('splits by local day, then into runs of one sender', () => {
    const at = (h: number, m = 0) => new Date(2026, 10, 14, h, m).toISOString();
    const days = chatRuns([
      { sentAt: at(9), sender: 'Ana', fromMe: false },
      { sentAt: at(9, 5), sender: 'Ana', fromMe: false },
      { sentAt: at(9, 6), sender: 'You', fromMe: true },
      { sentAt: at(11), sender: 'You', fromMe: true },
      { sentAt: new Date(2026, 10, 15, 8).toISOString(), sender: 'Ana', fromMe: false },
    ], new Date(2026, 10, 15, 12));
    expect(days.map((day) => day.label)).toEqual(['Yesterday', 'Today']);
    expect(days[0].runs.map((run) => run.messages.length)).toEqual([2, 2]);
    expect(days[0].runs.map((run) => run.fromMe)).toEqual([false, true]);
  });

  it('tells senders apart by participant, falling back to the sender text', () => {
    const at = (m: number) => new Date(2026, 10, 14, 9, m).toISOString();
    const days = chatRuns([
      { sentAt: at(0), sender: 'Sam', senderParticipantID: 1, fromMe: false },
      { sentAt: at(1), sender: 'Sam', senderParticipantID: 2, fromMe: false },
      { sentAt: at(2), sender: 'Sam', senderParticipantID: 2, fromMe: false },
      { sentAt: at(3), sender: 'Sam', fromMe: false },
      { sentAt: at(4), sender: 'Sam', fromMe: false },
    ]);
    expect(days[0].runs.map((run) => run.messages.length)).toEqual([1, 2, 2]);
  });

  it('names older days with their date', () => {
    expect(dayLabel(new Date(2025, 0, 3), new Date(2026, 10, 15))).toContain('2025');
  });

  it('separates a sender name from its address', () => {
    expect(splitSender('Claire <+33600000000>')).toEqual({ name: 'Claire', address: '+33600000000' });
    expect(splitSender('Chat sender')).toEqual({ name: 'Chat sender', address: '' });
  });

});

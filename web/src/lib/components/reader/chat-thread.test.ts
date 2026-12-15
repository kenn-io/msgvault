import { afterEach, describe, expect, it, vi } from 'vitest';

import { bubbleText, chatRuns, linkify } from './chat-thread';

describe('chat-thread', () => {
  afterEach(() => vi.unstubAllEnvs());
  it('shows message text as written, dropping only the markers of iMessage attachments', () => {
    const attachments = [{ id: 1, stored: true, filename: 'a.jpg', mimeType: 'image/jpeg', sizeBytes: 1 }];
    const marked = { messageType: 'imessage', attachments };
    expect(bubbleText('[video] is the tag I use', marked)).toBe('[video] is the tag I use');
    expect(bubbleText('[file: agenda.pdf] ↷ Forwarded', marked)).toBe('[file: agenda.pdf] ↷ Forwarded');
    expect(bubbleText('\ufffc', marked)).toBe('');
    expect(bubbleText('\ufffchello', marked)).toBe('hello');
    expect(bubbleText('\ufffc  \ufffc', marked)).toBe('  ');
    expect(bubbleText('a\ufffcb', { messageType: 'imessage', attachments: [] })).toBe('a\ufffcb');
    expect(bubbleText('a\ufffcb', { messageType: 'whatsapp', attachments })).toBe('a\ufffcb');
  });

  it('links http URLs and leaves unsupported addresses as text', () => {
    expect(linkify('(see https://x.org/b_(c)) mailto:a@b.co, ftp://x.org/f, www.x.org')).toEqual([
      { text: '(see ' },
      { text: 'https://x.org/b_(c)', href: 'https://x.org/b_(c)' },
      { text: ') mailto:a@b.co, ftp://x.org/f, www.x.org' },
    ]);
  });

  it('splits by local day and sender identity', () => {
    vi.stubEnv('TZ', 'America/New_York');
    const at = (day: number, minute: number) => day === 14
      ? `2026-11-15T04:${56 + minute}:00Z`
      : `2026-11-15T05:0${minute}:00Z`;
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
    expect(days[0].label).toContain('14');
    expect(days[1].label).toContain('15');
    expect(days[0].runs.map((run) => run.messages.length)).toEqual([2, 2]);
    expect(days[0].runs.map((run) => run.fromMe)).toEqual([false, true]);
    expect(days[1].runs.map((run) => run.messages.length)).toEqual([1, 2, 2]);
  });

});

import { describe, expect, it } from 'vitest';

import { freshSnippet, gapLabel, splitReply } from './mail-thread';

describe('mail-thread', () => {
  it('folds an Outlook reply header and what follows', () => {
    const body = 'Hi Sam,\r\n\r\nDo you have any updates?\r\n\r\nBest, Omar\r\n________________________________\r\nFrom: Omar <omar@example.com>\r\nSent: Tuesday, October 27, 2026 9:46 AM\r\nTo: Sam\r\n\r\nOld text';
    expect(splitReply(body)).toEqual({
      fresh: 'Hi Sam,\n\nDo you have any updates?\n\nBest, Omar',
      folded: '________________________________\nFrom: Omar <omar@example.com>\nSent: Tuesday, October 27, 2026 9:46 AM\nTo: Sam\n\nOld text',
    });
  });

  it('folds Gmail and French attributions, even wrapped', () => {
    expect(splitReply('Yes.\n\nOn Tue, 3 Nov 2026 at 09:12, Ana <ana@example.com> wrote:\n> Can you?').fresh).toBe('Yes.');
    expect(splitReply('Oui.\n\nLe mar. 3 nov. 2026 à 09:12, Ana <ana@example.com> a écrit :\n> Tu peux ?').fresh).toBe('Oui.');
    expect(splitReply('Sure.\n\nOn Tue, 3 Nov 2026 at 09:12, Ana Lopez\n<ana@example.com> wrote:\n> Can you?').fresh).toBe('Sure.');
  });

  it('folds the signature and trailing quoted lines', () => {
    expect(splitReply('Thanks!\n-- \nSam\n+1 555 0100').fresh).toBe('Thanks!');
    expect(splitReply('Thanks!\n-- \nSam').fresh).toBe('Thanks!');
    expect(splitReply('Thanks!\n-- \nSam\n\nOn Tue, Ana wrote:\n> old')).toEqual({ fresh: 'Thanks!', folded: '-- \nSam\n\nOn Tue, Ana wrote:\n> old' });
    expect(splitReply('Thanks!\n--\nSam').folded).toBe('');
    expect(splitReply('Agreed.\n\n> earlier\n>\n> more').fresh).toBe('Agreed.');
    for (const signature of ['Ana\n', 'Ana\n\nEngineering']) {
      expect(splitReply(`Thanks!\n-- \n${signature}`)).toEqual({ fresh: 'Thanks!', folded: `-- \n${signature.trim()}` });
    }
    const mid = 'Hello.\n-- \nP.S. One more thing.\nOn Mon, Bob wrote:\n> Question\nMy answer.';
    expect(splitReply(mid)).toEqual({ fresh: mid, folded: '' });
    const answer = 'Hello.\n-- \nP.S. Here is my answer.';
    expect(splitReply(answer)).toEqual({ fresh: answer, folded: '' });
    const blank = 'Hello.\n-- \n\nP.S. Here is my answer.';
    expect(splitReply(blank)).toEqual({ fresh: blank, folded: '' });
  });

  it('folds trailing quoted history before a signature', () => {
    const body = 'My reply.\n\nOn Monday, Ana wrote:\n> Old message\n\n-- \nSam';
    expect(splitReply(body)).toEqual({ fresh: 'My reply.', folded: 'On Monday, Ana wrote:\n> Old message\n\n-- \nSam' });
    expect(freshSnippet(body)).toBe('My reply.');
  });

  it('keeps a quote-only Outlook message unfolded and omits it from the snippet', () => {
    const body = '\nFrom: Ana <ana@example.com>\nSent: Monday\n\nOld message';
    expect(splitReply(body)).toEqual({ fresh: body.trim(), folded: '' });
    expect(freshSnippet(body)).toBe('');
  });

  it('keeps inline quoting and plain bodies whole', () => {
    const inline = '> Can you come?\nYes, at 10.\n> And bring the file?\nSure.';
    expect(splitReply(inline)).toEqual({ fresh: inline, folded: '' });
    expect(splitReply('Just text.')).toEqual({ fresh: 'Just text.', folded: '' });
    expect(splitReply('> only a quote').folded).toBe('');
  });

  it('keeps bottom-posted and interleaved answers visible', () => {
    const bottom = 'Hi Bob,\n\nOn Mon, Bob wrote:\n> When?\n\nFriday works.';
    const inline = 'Thanks.\n\nOn Mon, Bob wrote:\n> Q1?\nYes.\n> Q2?\nNo.';
    expect(splitReply(bottom)).toEqual({ fresh: bottom, folded: '' });
    expect(splitReply(inline)).toEqual({ fresh: inline, folded: '' });
  });

  it('gives one line of the new words', () => {
    expect(freshSnippet('Hi Ana,\n\nFriday works.\n\nOn Mon, Ana wrote:\n> When?')).toBe('Hi Ana, Friday works.');
    expect(freshSnippet('a'.repeat(300), 20)).toHaveLength(20);
    expect(freshSnippet('On Tue, Ana wrote:\n> old')).toBe('');
    expect(freshSnippet('On Tue, Ana wrote:')).toBe('');
    expect(freshSnippet('El lunes, Ana\nescribió:')).toBe('');
    expect(freshSnippet('> old\nAnswer')).toBe('Answer');
    expect(freshSnippet('On Monday, Ana wrote:\n> When?\n\nFriday works.')).toBe('Friday works.');
    expect(freshSnippet('El lunes, Ana\nescribió:\n> ¿Cuándo?\n\nEl viernes.')).toBe('El viernes.');
    expect(splitReply('Sí.\n\nEl lunes, Ana\nescribió:\n> ¿Cuándo?').fresh).toBe('Sí.');
  });

  it('labels the pause between two messages', () => {
    const at = (iso: string, fromMe = false) => ({ sentAt: iso, fromMe });
    expect(gapLabel(at('2026-11-10T14:00:00Z'), at('2026-11-10T14:30:00Z'))).toBe('');
    expect(gapLabel(at('2026-11-10T14:00:00Z'), at('2026-11-10T16:10:00Z'))).toBe('2 h later');
    expect(gapLabel(at('2026-11-10T14:00:00Z'), at('2026-11-13T14:27:00Z'))).toBe('3 days later');
    expect(gapLabel(at('2026-11-14T12:00:00Z', true), at('2026-11-18T12:38:00Z', true)))
      .toBe('Followed up after 4 days without a reply');
    expect(gapLabel(at('2026-10-22T00:13:00Z', true), at('2026-10-23T16:01:00Z', true))).toBe('1 day later');
  });
});

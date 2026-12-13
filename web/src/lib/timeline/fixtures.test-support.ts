import type { TimelineEntry, TimelinePerson, TimelineResult, TimelineUntrustedText } from '../api/generated/models';

const when = '2026-10-22T10:00:00Z';
const person: TimelinePerson = { person_id: 7, participant_id: 17, name: 'Alex Example', address: 'alex@example.test' };
const text = (value: string): TimelineUntrustedText => ({ text: value });

export const entries: TimelineEntry[] = [
  {
    kind: 'meeting',
    ref: 'evt:1@20261022T100000Z',
    anchor_ref: 'evt:1@20261022T100000Z',
    time: when,
    meeting: {
      untrusted_text: text('Planning meeting'),
      start: when,
      end: '2026-10-22T11:00:00Z',
      all_day: false,
      attendees: [person],
      linked_transcript_ids: [11],
    },
    open: [
      { tool: 'get_meeting_record', args: { ref: 'evt:1@20261022T100000Z' } },
      { tool: 'get_message', args: { id: 11 } },
    ],
  },
  {
    kind: 'burst',
    ref: 'conv:3',
    anchor_ref: 'msg:13',
    time: when,
    burst: {
      channel: 'email',
      people: [person],
      inbound: 2,
      outbound: 1,
      message_count: 3,
      first_at: when,
      last_at: when,
      anchor_message_id: 13,
      untrusted_text: text('A conversation preview'),
    },
    open: [
      { tool: 'list_messages', args: { conversation_id: 3 } },
      { tool: 'get_message', args: { id: 13 } },
    ],
  },
  {
    kind: 'message',
    ref: 'msg:14',
    anchor_ref: 'msg:14',
    time: when,
    anchor: true,
    message: {
      channel: 'email',
      direction: 'inbound',
      people: [person],
      untrusted_text: text('<img src=x onerror=alert(1)>'),
    },
    open: [
      { tool: 'get_message', args: { id: 14 } },
      { tool: 'list_messages', args: { conversation_id: 3 } },
    ],
  },
  {
    kind: 'loop',
    ref: 'conv:5',
    anchor_ref: 'msg:16',
    time: when,
    loop: {
      kind: 'reply_owed',
      channel: 'email',
      person,
      owed_since: '2026-10-20T10:00:00Z',
      untrusted_text: text('Follow up on proposal'),
    },
    open: [
      { tool: 'list_messages', args: { conversation_id: 5 } },
      { tool: 'get_message', args: { id: 16 } },
    ],
  },
  {
    kind: 'note',
    ref: 'note:17',
    anchor_ref: '2026-10-22',
    time: when,
    note: {
      author: 'owner',
      untrusted_text: text('Authored daily note'),
    },
    open: [],
  },
];

export function golden(): TimelineResult {
  return structuredClone({
    mode: 'day',
    timezone: 'UTC',
    timezone_is_default: false,
    now: when,
    window: { from: '2026-10-21', to: '2026-10-22' },
    open_loops: [entries[3]!],
    upcoming: [entries[0]!],
    days: [
      {
        date: '2026-10-22',
        meetings: [entries[0]!],
        bursts: [entries[1]!],
        notes: [entries[4]!],
      },
    ],
  });
}

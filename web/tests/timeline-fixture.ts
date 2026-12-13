import type { Page } from '@playwright/test';
import { meetingMetrics } from '../src/lib/meetings/fixtures.test-support';
import { stubOperationStatus } from './kit-ui';

const ZONE = 'America/Chicago';
const NOW = '2026-10-22T15:00:00Z';
const alex = { person_id: 7, participant_id: 17, name: 'Alex Example', address: 'alex@example.test' };
const jordan = { participant_id: 23, name: 'Jordan Sample', address: 'jordan@example.test' };

type Entry = Record<string, unknown>;

function meeting(day: string, id: number, title: string, transcripts: number[] = []): Entry {
  const ref = `evt:${id}@${day.replaceAll('-', '')}T140000Z`;
  return {
    kind: 'meeting', ref, anchor_ref: ref, time: `${day}T14:00:00Z`,
    meeting: {
      untrusted_text: { text: title }, start: `${day}T14:00:00Z`, end: `${day}T14:30:00Z`,
      attendees: [alex, { name: 'Jordan Sample', address: 'jordan@example.test' }],
      linked_transcript_ids: transcripts,
    },
    open: [
      { tool: 'get_meeting_record', args: { ref } },
      ...transcripts.map((transcript) => ({ tool: 'get_message', args: { id: transcript } })),
    ],
  };
}

function allDay(day: string, id: number, title: string): Entry {
  const next = new Date(`${day}T00:00:00Z`);
  next.setUTCDate(next.getUTCDate() + 1);
  const ref = `evt:${id}@${day.replaceAll('-', '')}`;
  return {
    kind: 'meeting', ref, anchor_ref: ref, time: `${day}T00:00:00Z`,
    meeting: {
      untrusted_text: { text: title }, start: `${day}T00:00:00Z`, end: next.toISOString(), all_day: true,
      start_date: day, end_date: next.toISOString().slice(0, 10),
    },
    open: [{ tool: 'get_meeting_record', args: { ref } }],
  };
}

function burst(time: string, messageID: number, conversationID: number, text: string, extra: Entry = {}): Entry {
  return {
    kind: 'burst', ref: `conv:${conversationID}`, anchor_ref: `msg:${messageID}`, time,
    burst: {
      channel: 'email', people: [alex], inbound: 2, outbound: 1, message_count: 3, first_at: time, last_at: time,
      anchor_message_id: messageID, untrusted_text: { text },
    },
    open: [
      { tool: 'list_messages', args: { conversation_id: conversationID } },
      { tool: 'get_message', args: { id: messageID } },
    ],
    ...extra,
  };
}

function message(time: string, id: number, text: string, anchor = false): Entry {
  return {
    kind: 'message', ref: `msg:${id}`, anchor_ref: `msg:${id}`, time, ...(anchor ? { anchor: true } : {}),
    message: { channel: 'chat', direction: id % 2 ? 'inbound' : 'outbound', people: [jordan], untrusted_text: { text } },
    open: [{ tool: 'get_message', args: { id } }, { tool: 'list_messages', args: { conversation_id: 3 } }],
  };
}

function loop(messageID: number, text: string, kind = 'reply_owed'): Entry {
  return {
    kind: 'loop', ref: `conv:${messageID}`, anchor_ref: `msg:${messageID}`, time: '2026-10-20T16:00:00Z',
    loop: { kind, channel: 'email', person: alex, owed_since: '2026-10-20T16:00:00Z', untrusted_text: { text } },
    open: [
      { tool: 'list_messages', args: { conversation_id: messageID } },
      { tool: 'get_message', args: { id: messageID } },
    ],
  };
}

function note(day: string, text: string): Entry {
  return { kind: 'note', ref: `note:${day}`, anchor_ref: day, time: `${day}T12:00:00Z`, note: { untrusted_text: { text } }, open: [] };
}

function activeDay(date: string): Entry {
  return {
    date,
    meetings: [allDay(date, 30, 'Harbor survey offsite'), meeting(date, 31, 'Planning review', [11, 12])],
    bursts: [
      burst(`${date}T15:20:00Z`, 13, 3, 'Draft agenda for the harbor survey kickoff, with the open questions from last week'),
      burst(`${date}T18:05:00Z`, 14, 4, 'Travel dates', { hidden_text: true }),
    ],
    notes: [note(date, 'Asked Alex for the revised survey budget.')],
  };
}

function envelope(mode: string, from: string, to: string, extra: Entry): Entry {
  return { mode, timezone: ZONE, timezone_is_default: false, now: NOW, window: { from, to }, ...extra };
}

function dayResult(date: string | null): Entry {
  if (date === null) {
    return envelope('day', '2026-10-21', '2026-10-22', {
      open_loops: [loop(16, 'Follow up on the survey proposal'), loop(18, 'Venue contract', 'awaiting_reply')],
      upcoming: [meeting('2026-10-23', 32, 'Budget check-in')],
      days: [activeDay('2026-10-22'), { date: '2026-10-21', bursts: [burst('2026-10-21T20:10:00Z', 19, 5, 'Thanks for the notes')] }],
    });
  }
  // The 20th is a quiet day, for the empty state.
  return envelope('day', date, date, { days: [date === '2026-10-20' ? { date } : activeDay(date)] });
}

function personResult(reference: string): Entry {
  const saved = reference === 'person:7';
  return envelope('relationship', '2026-09-01', '2026-10-22', {
    person: saved
      ? {
          ...alex, interaction_count: 42, inferred_channel: 'email', last_contact_at: '2026-10-21T20:10:00Z',
          cadence_status: 'overdue', cadence_due_at: '2026-10-15T00:00:00Z',
          brief: { text: 'Leads the harbor survey. Prefers short written updates before meetings.' },
          agenda: ['Confirm the survey dates', 'Share the draft budget'],
        }
      : { participant_id: 23, name: 'Jordan Sample', address: 'jordan@example.test', interaction_count: 3 },
    open_loops: saved ? [loop(16, 'Follow up on the survey proposal')] : [],
    history: [
      meeting('2026-10-22', 31, 'Planning review', [11]),
      burst('2026-10-21T20:10:00Z', 19, 5, 'Thanks for the notes'),
      burst('2026-10-02T13:00:00Z', 21, 6, 'Intro and first questions about the survey scope'),
    ],
    ...(saved
      ? {
          loops_incomplete: true, loops_skipped_unparseable: 2, truncated: true,
          calendar_warnings: [{ ref: 'evt:90', reason: 'recurrence rule is not supported' }],
        }
      : {}),
  });
}

function aroundResult(around: string, before: number, after: number): Entry {
  const center = Date.parse('2026-10-22T15:20:00Z');
  const history = [];
  for (let offset = -before; offset <= after; offset += 1) {
    const time = new Date(center + offset * 3_600_000).toISOString();
    history.push(message(time, 500 + offset, offset === 0 ? 'Draft agenda for the harbor survey kickoff' : `Neighboring message ${offset}`, offset === 0));
  }
  return envelope('anchor', '2026-10-21', '2026-10-23', {
    anchor: { ref: around, kind: 'message', time: new Date(center).toISOString() },
    history,
  });
}

const people = [
  { id: 7, display_name: 'Alex Example', organizations: ['Harbor Survey Group'] },
  { id: 8, display_name: 'Alexis Placeholder', organizations: [] },
  { id: 9, display_name: 'Morgan Sample', organizations: ['Example Org'] },
].map((person) => ({ ...person, vcard_uid: `example-${person.id}`, revision: 1, carddav_bindings: [], categories: [], contact_state: 'active' }));

/** Mocks the daemon for the Timeline workspace and records each timeline request's query. */
export async function installTimeline(page: Page): Promise<{ requests: URLSearchParams[] }> {
  const requests: URLSearchParams[] = [];
  await page.route('**/api/session', (route) => route.fulfill({ json: { auth_mode: 'loopback', https: false, plain_http_warning: false } }));
  await page.route('**/api/v1/sources/status', (route) => route.fulfill({ json: { sources: [] } }));
  await page.route('**/api/v1/saved-views', (route) => route.fulfill({ json: { saved_views: [] } }));
  await page.route('**/api/v1/explore', (route) => route.fulfill({ json: { rows: [], total_count: 0, cache_revision: 'timeline', search_provenance: {} } }));
  await stubOperationStatus(page);
  await page.route('**/api/v1/people/directory**', (route) => {
    const query = (new URL(route.request().url()).searchParams.get('q') ?? '').toLowerCase();
    return route.fulfill({ json: { people: people.filter((person) => person.display_name.toLowerCase().includes(query)) } });
  });
  await page.route('**/api/v1/meetings/metrics', (route) => route.fulfill({ json: meetingMetrics({
    totals: { meeting_count: 1, known_duration_count: 0, unknown_duration_count: 1, total_known_seconds: 0, average_known_seconds: 0 },
  }) }));
  const transcript = {
    id: 11, conversation_id: 8, subject: 'Planning review', message_type: 'meeting_transcript',
    from: 'Alex Example', to: [], sent_at: '2026-10-22T14:00:00Z', body: 'Planning review transcript', attachments: [],
  };
  await page.route('**/api/v1/messages/11', (route) => route.fulfill({ json: transcript }));
  await page.route('**/api/v1/conversations/8**', (route) => route.fulfill({ json: {
    id: 8, anchor_id: 11, has_before: false, has_after: false, total: 1, messages: [transcript],
  } }));
  await page.route(/\/api\/v1\/timeline(\?|$)/, (route) => {
    const query = new URL(route.request().url()).searchParams;
    requests.push(query);
    const mode = query.get('mode');
    if (mode === 'relationship') {
      const reference = query.get('with') ?? '';
      if (reference === 'Alex') {
        return route.fulfill({ status: 409, json: {
          error: 'ambiguous_reference', message: 'Choose a person from candidates',
          candidates: [
            { person_id: 7, participant_id: 17, display_name: 'Alex Example', address: 'alex@example.test' },
            { participant_id: 23, display_name: 'Jordan Sample', address: 'jordan@example.test' },
          ],
        } });
      }
      return route.fulfill({ json: personResult(reference) });
    }
    if (mode === 'anchor') {
      return route.fulfill({ json: aroundResult(query.get('around') ?? '', Number(query.get('before') ?? 5), Number(query.get('after') ?? 5)) });
    }
    return route.fulfill({ json: dayResult(query.get('date')) });
  });
  return { requests };
}

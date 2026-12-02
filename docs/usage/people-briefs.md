---
last_edited: "2026-11-11"
title: Person Briefs
description: Remember what someone recently shared before your next conversation, with links to the archived sources.
---

A person brief summarizes what someone recently shared and links back to the
archived messages behind it. Read one before a call or message to refresh your
memory on what was going on and what you might ask about next.

Briefs draw from the person's own messages across supported chat and text
sources: Apple Messages/iMessage, Beeper, Discord, Facebook Messenger, Google
Messages, iMazing Messages, Inline, Matrix, Slack/Slackdump, SyncTech SMS,
Teams, Telegram, and WhatsApp. Email, meeting
transcripts, and documents are excluded. An email-only contact cannot receive a
brief yet. In a direct conversation with a complete provider roster, a brief
may also check your own messages for a specific earlier thank-you; those messages
do not become facts about the other person. After upgrading, verify your provider again and explicitly consent to this expanded disclosure before generating briefs.

## Generate your first brief

Before generating a brief, meet these prerequisites:

1. [Configure a provider](/docs/usage/people-automation/#configure-a-provider)
   and consent to sending it archive text. Make sure the provider profile allows
   sensitive content and includes `conversation_text` in its allowed sources.
2. Restart the daemon after enabling sweeps or changing the selected provider.
3. Find the person's stable profile ID with `msgvault person list`. If they do
   not have a profile yet, [promote them](/docs/usage/people/#promote-a-durable-person)
   first.

Then enroll the person, generate the brief, and read it, replacing `7` with their
profile ID:

```bash
msgvault person brief enroll 7 --track
msgvault person brief generate 7
msgvault person brief show 7
```

Enrollment turns on briefs for that person. Passing `--track` also enables
profile tracking if it is not already on; without `--track`, the person must
already be tracked. Tracking alone does not enable briefs.

Running `generate` sends eligible archive text to your selected provider, spends
its configured budget, and waits for the attempt to finish. If no eligible
messages exist within the profile's source and date limits, no brief is
produced. A separate profile extraction step may update facts from a limited set
of messages, while any attributes suggested by the brief stay in its saved
structure for your review and do not change profile facts.

If brief generation fails, profile extraction still commits. Automatic retries
follow the sweep's retry delay instead of retrying on every daemon tick, and
running `person brief generate` again bypasses that delay.

## Read and manage briefs

In the Web UI, open **People**, select the person's **Details** tab, and find
**Last time we talked**. From that card, you can enroll the person or generate a
brief, expand a sentence to see its sources, and open the history to inspect
version dates and status. Event details show the saved event sentence. To read earlier paragraphs and sources, run
`msgvault person brief history 7 --json`. If a source cannot be tied to an
individual sentence, the card labels it as a source for the whole brief. Turning
enrollment off hides the brief and history in the card, while saved versions
remain available through the CLI and API.

In the TUI People browser, the Overview tab shows the brief. Press `b` to read
its details and sources, then press `b` or `Esc` to return. Press `:` to run
`brief enroll`, `brief generate`, or `brief reject <reason>`. Enrolling in the
TUI also turns on tracking.

| Command | Effect |
|---|---|
| `msgvault person brief show 7` | Read the current brief |
| `msgvault person brief history 7 --limit 5` | List the five newest versions with their dates and status |
| `msgvault person brief history 7 --json` | Read saved paragraphs and sources as JSON |
| `msgvault person brief enrollments --limit 20` | List a page of tracked, enrolled people |
| `msgvault person brief generate 7` | Generate now, using provider budget |
| `msgvault person brief reject 7 --reason "merges two different threads"` | Remove the current brief from view and let the next eligible run replace it; the reason is optional |
| `msgvault person brief unenroll 7` | Stop future generation while keeping saved versions |

Every command accepts `--json` to print the daemon's response. MCP assistants
can read the current brief with `get_person_profile`, though MCP does not
generate, reject, or enroll briefs. For response details, see
[MCP brief text](/docs/usage/chat/#brief-text-is-data) and the
[brief API](/docs/api-server/#get-apiv1peopleidbrief).

## Review reasons to say thanks

A brief may suggest up to three specific things the person did for you, with
the exact contribution cited. A later specific thank-you can be shown as
already thanked when the archive proves the direct conversation and sender.
Otherwise the prior-thanks status is unknown. The owner API can list and dismiss
these suggestions; see [appreciation suggestions](/docs/api-server/#person-appreciation-suggestions).
The provider judges whether a message describes completed help and whether a
thank-you refers to that help. If it incorrectly pairs a bare “Thanks!” with a
contribution, the suggestion can appear as already thanked.
Dismissal persists across later briefs. The current brief hides dismissed or
unsupported suggestions, while its history remains an immutable snapshot.

Read saved suggestions and their selected citations without a provider call:

```bash
msgvault person appreciations list 7 --json
msgvault person appreciations dismiss 7 "<returned-key>" --json
```

Use the returned key unchanged. Dismissal is durable and cannot be undone here;
the response carries the daemon's audit values. An empty list means no supported,
undismissed suggestions, not that no help occurred. A missing current brief and a
retired key return errors. See the [API contract](/docs/api-server/#person-appreciation-suggestions).

For a weekly review, page tracked, enrolled people with `msgvault person brief enrollments
--limit 20 --json`, using the last person ID as `--after-id` after a full page.
The daemon filters the list by current tracking. Direct appreciation review
remains available after unenrollment. Do not refresh just because a list is empty or old. Generate
only when you explicitly want a refresh; it spends provider budget.

## Follow up on temporary events

Briefs can remember an explicit temporary event the person mentioned, such as a
move, interview, or trip. Each event keeps its announcement quote and, when
available, a later outcome quote. It stays in the existing brief history;
it does not become a profile attribute, observation, or task.

| State | What the brief shows |
|---|---|
| Upcoming | The event summary, without a question that assumes it has happened. |
| Follow-up | A question about the event. A dated event enters this state at midnight UTC after its full calendar day. An undated event gets a neutral check-in. |
| Resolved | The summary marked resolved, with no follow-up question. This needs a later explicit outcome or cancellation; a passed date or silence is insufficient. |

This is part of scheduled brief generation, with the same enrollment, tracking,
provider consent, source limits, and budgets. Reading a saved brief makes no
provider call. Existing briefs get one initial event-aware refresh after an
upgrade, using the configured item, byte, and budget limits. A date becoming
due can trigger a new version without another message. New activity can refresh
retained unresolved events before the usual seven-day interval, so an outcome that reaches the evidence window can retire its question.
A failed refresh uses the normal retry delay.

Event memory holds at most eight events, with one event per source message.
A new event is not saved while all eight retained events are unresolved; a
resolved slot can be reused.
The sweep re-reads their sources even after they leave the ordinary overlap
window. Supported prior events survive a provider omission, and a supported
resolution cannot be reopened by omitting its outcome. Unresolved events remain
eligible for refresh until an outcome or source loss. Resolved entries can make
room under evidence-window limits. If supported active memory and its sources
cannot fit, the refresh defers and preserves the current brief. This deferral may
appear as an internal failure; increase `max_items` or `max_bytes` under
`[people.sweep.brief]`, or reject the brief to clear its derived event memory.
The paragraph limit is soft when needed to keep retained event summaries and
questions visible; ordinary items are still trimmed.
All retained event sentences keep their source links.

The evidence window is bounded, so this is not a complete event ledger. A burst
of newer messages or the byte limit can hide an outcome. After the first event-
aware brief, an older announcement cannot introduce a new event by replay or
backfill; the admission date only moves forward. This prevents old resolved
questions from reappearing when their memory leaves the eight-event set. Late
imports and rediscoveries with an event timestamp equal to the admission date
are also excluded.
Date normalization and classification are model interpretations, even though
source identity and exact quotes are checked separately. A saved event’s date
can change when an update cites a later message from the person with a revised
date. Without new evidence, the saved date remains unchanged, including when
it was initially unknown. Retiring a typed event does not semantically suppress
free-form model follow-ups on ordinary highlights.

If sources change or fall outside the provider's allowed dates, the next sweep
revalidates the event before reusing it. When no admissible evidence remains,
it retires the current event-aware paragraph while preserving its history. If
some evidence remains, a validated empty replacement after memory loss also
retires the current paragraph. Provider, parse, budget, and operational read
failures leave the current version intact for retry. After partial source loss,
a failed rebuild leaves the previous brief current until a retry succeeds; deleted
sources are flagged as unsupported when their status has been projected.
A successful replacement keeps only supported events. Restoring an excluded
source afterward does not restore an event that replacement discarded: its old
announcement remains at or before the admission date, even with forced generation.
Rejecting a brief clears that version's carried event memory and requests
regeneration. The admission date stays in place, so replaying an old
announcement cannot restore it. There is no individual event dismissal command.
No question is sent automatically, and no reminder or task is created.

## When briefs refresh

Scheduled sweeps generate a brief for an enrolled, tracked person who has none,
or whose latest brief was rejected. Otherwise, they wait for new activity and
either a brief at least seven days old or a planned contact date within three
days. Retained temporary events also refresh when their date becomes due, or
when new activity may update their outcome. Event source revalidation can
retire a paragraph even without a new message. When allowed sources return,
a scheduled sweep can restore a retired brief from its retained event memory
without waiting for new activity. This does not restore events discarded by a
successful replacement. The sweep checks these conditions even when profile
extraction has already caught up with the archive.

Running `generate` bypasses those timing and new-activity checks, though it
still requires enrollment, an enabled provider with consent, eligible messages,
and available budget. Regenerating saves a new dated version and keeps earlier
versions in history, while rejecting a brief hides it until a replacement is
generated.

The default paragraph limit is 560 characters. Retained event sentences can
exceed it so a due question is not silently omitted. You can change generation timing,
input limits, and output limits in
[brief configuration](/docs/configuration/#peoplesweepbrief), or turn off brief
generation for everyone without removing enrollments.

## Sources and saved versions

Each retained statement cites archive items. If a source is later deleted,
edited, or reassigned, its citation is marked unsupported. To fit the paragraph
limit, msgvault trims whole items, and `dropped_item_count` records both those
removals and any content rejected during validation.

Saved briefs live in your archive; they are not published to CardDAV or included
in people search. Generating a brief sends message text to your consented
provider, whereas reading an existing one makes no provider call. Suggested
profile facts go through the same evidence checks as other automatically
extracted facts.

When you merge profiles, msgvault keeps the surviving person's brief history and
removes the other person's versions. The absorbed person's enrollment transfers
only if the survivor was not already enrolled.

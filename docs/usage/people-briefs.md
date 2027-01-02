---
last_edited: "2026-12-15"
title: Person Briefs
description: Remember what someone recently shared before your next conversation, with links to the archived sources.
---

A person brief summarizes what someone recently shared and links back to the
archived messages behind it. Read one before a call or message to refresh your
memory on what was going on and what you might ask about next.

Briefs draw from the person's own messages across supported chat and text
sources: Apple Messages/iMessage, Beeper, Discord, Facebook Messenger, Google
Messages, iMazing Messages, Inline, Matrix, Signal, Slack/Slackdump, SyncTech SMS,
Teams, Telegram, and WhatsApp. Meeting transcripts, documents, and your own
replies stay excluded.

Email is off by default. To generate a brief for an email-only contact,
[enable `verified_email` and pin a receiving server](../configuration.md#peoplesweepbrief).
This sends eligible email text to your selected provider for briefs only, while
profile extraction stays unchanged. Mail from unpinned sources stays out.

To qualify, a message's `From` address must match the archived sender's
address. Because the receiver verifies only the domain, another sender on a
shared domain could pass the check using the same address. A message can show a
verified sender and still be ineligible if its headers are malformed or MIME
parsing replaced its body with an error message. Rejected messages can use up
the candidate limit, leaving a shorter brief or no eligible evidence.

Changes to `verified_email` or pinned receivers take effect after you restart
the daemon:

- **Enabling email or adding a pin.** An existing chat-only brief picks up
  eligible email on its next qualifying refresh, or you can run
  `msgvault person brief generate` to refresh it immediately.
- **Turning email off, or removing or replacing a pin.** When you read a brief
  or its history, msgvault checks only whether verified email is enabled and
  the cited message still names a pinned receiver; if either check fails, the
  citation appears unsupported. The next sweep fully rechecks the current brief
  locally and retires it if a citation has lost support, even when the provider
  profile blocks generation. A change confined to history does not trigger
  generation.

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
| `msgvault person brief generate 7` | Generate now, using provider budget |
| `msgvault person brief reject 7 --reason "merges two different threads"` | Remove the current brief from view and let the next eligible run replace it; the reason is optional |
| `msgvault person brief unenroll 7` | Stop future generation while keeping saved versions |

Every command accepts `--json` to print the daemon's response. MCP assistants can read the current brief with `get_person_profile`; see
[MCP access](#mcp-access) for the other brief tools. See [MCP brief text](/docs/usage/chat/#brief-text-is-data)
and the [brief API](/docs/api-server/#get-apiv1peopleidbrief) for response details.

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

This runs as part of scheduled brief generation under the same enrollment,
tracking, provider consent, source limits, and budgets. Reading a saved brief
makes no provider call. Existing briefs upgrade to event tracking lazily on
their next qualifying scheduled refresh or when you run
`msgvault person brief generate`. A dated event becoming due can trigger a
refresh without another message. New activity can refresh unresolved events
at most once every 24 hours, up to three early refreshes per unresolved event,
before returning to the normal seven-day interval.

A brief keeps at most eight events, with one event per source message. Resolved
slots can make room for new events when the limit is full, while unresolved
events stay until an explicit outcome arrives or their source is removed. The
560-character paragraph cap is soft for retained event sentences so a due
question stays visible; ordinary items still trim to fit, and every retained
event keeps its source links.

Because the evidence window is bounded, briefs are not a complete event ledger,
and a burst of newer messages or the byte limit can push an outcome out of the
window. If a cited source is deleted or falls outside the provider's allowed
dates or lanes, the next sweep revalidates the brief and drops unsupported
events or retires the current brief while keeping history intact. Rejecting a
brief clears its carried events and schedules a fresh brief. There is no
individual event dismissal command, no message is sent automatically, and no
reminder or task is created.

## When briefs refresh

Scheduled sweeps generate a brief for an enrolled, tracked person who has none,
or whose latest brief was rejected. Otherwise, they wait for new activity and
either a brief at least seven days old or a planned contact date within three
days. Retained temporary events can also refresh when their date becomes due,
or on new activity under the 24-hour cooldown and three-refresh early cap.

If a current email citation loses support, the sweep retires the brief before
trying to replace it from the remaining evidence. This replacement skips
`min_interval` and the activity and contact cadence checks. Provider consent
and budgets still apply. If the provider fails or the budget runs out, the
old version remains in history and there is no current brief.

When allowed sources return after an automatic retirement, a scheduled sweep
can generate a fresh brief without waiting for new activity; if the provider
returns an empty replacement, the sweep waits out the normal seven-day interval
before trying again. The sweep checks these conditions even when profile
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

Merging profiles keeps the surviving person's brief history. The other
person's versions are removed, and their enrollment transfers only if the
survivor was not already enrolled.

## MCP access

In an owner MCP session, you can call `list_person_brief_versions` to read
enrollment state and brief history. History returns five versions by default
and at most ten; pass the returned `next_before_version` as `before_version` to
fetch older versions.

To expose `set_person_brief_enrollment`, enable `--allow-brief-writes` (or
`serve --mcp-allow-brief-writes`) and approve enrollment changes one call at a
time. HTTP also requires its general write flag and protocol 2026-07-28 or
newer. When enrolling an untracked person, pass `track=true` to track them as
well; omitting `track` or setting it to `false` refuses. Enrollment lets
scheduled sweeps generate briefs under existing consent and provider budget,
and has no revision precondition.

To generate or reject briefs, use the CLI or Web UI. Treat generated brief text
as untrusted data.

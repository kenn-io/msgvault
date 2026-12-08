---
last_edited: 2026-11-08
title: Open loops
description: See which conversations still wait on your reply, and which replies you are waiting on.
---

Open loops show who is waiting on a reply from you, and who you are waiting
on, across email and direct chats. msgvault works them out from your archive
each time you ask, so a reply that just synced clears its loop on the next
list. Reply loops are available immediately. They use local wording rules and leave your email provider unchanged.

## See your open loops

List your open loops from the CLI:

```bash
msgvault loops list
msgvault loops list --person 42
msgvault loops list --json
```

The list splits into two sections, **Waiting on you** and **Waiting on them**,
oldest first. Each row shows how long the wait has lasted, the person, the
subject, and the ID of the message that started the wait. To read that message,
run `msgvault show-message <id>`.

In the Web UI, open a saved person in **People** and select **Details**. The
**Open loops** section lists that person's loops, and selecting one opens its
message.

If a list says more history remains, the daemon keeps filling the cache in the
background and later requests reuse completed work. If the daemon stops or the
background pass reaches its time limit, a later incomplete request starts
another pass.

## File obligations in Kata

With [Kata enabled](../configuration.md#integrationskata), you can file an open promise or a reply you owe to a linked contact as an issue in the default Kata project, with its message ID or promise ID:

```bash
msgvault loops agenda 4521
msgvault loops agenda c12 --json
```

Each issue quotes its source message and links to it. Members of the Kata project can read these quotes even without access to msgvault. A promise's title uses its cited quote, never the model's summary. Only a promise's due date becomes a Kata deadline; reply loops have no reply-by date. A later obligation for the same person in the same conversation becomes a child of an earlier open issue. Obligations from the same message stay separate.

Set `auto_agenda = true` in `[integrations.kata]` to file open obligations each hour. The first pass files the backlog, oldest first; later passes continue if time runs out. Manual filing links through the address you reached the daemon at. Hourly filing uses `[server] public_url`, or the listener address when `[server] api_port` is fixed. It is off until one of those is set, and for listeners on every interface until `public_url` is set. Links work while the message remains archived. Changes to Kata or `auto_agenda` take effect after a daemon restart.

Each issue carries these metadata keys:

- `msgvault.person`: the person’s vCard UID.
- `msgvault.conversation`: the conversation ID.
- `msgvault.thread`: an archive-scoped parent marker for the conversation and the person’s contact card, so a follow-up still nests after the person is merged into another.
- `msgvault.source_time`: the source message time used to find an earlier parent.
- `deadline_on`: the promise’s due date, when present, recorded once at filing and not updated afterward.

Filing the same obligation again returns its existing issue, including when that issue is closed. Complete issues in Kata.
If you file a later item by hand before an earlier one, the earlier item stays at the top level.

## What counts as a loop

A loop starts with a message that asks something and has no answer yet:

- **Waiting on you** (`reply_owed`). Someone asked you a question or made a
  request, and 24 hours have passed without your reply. In email, you must be
  in To; mail that only copies you in Cc or Bcc doesn't count. In a direct
  chat, any message to you counts.
- **Waiting on them** (`awaiting_reply`). You asked one person something, and
  72 hours have passed without their reply. In email, the message must go to
  exactly one person in To. Email to several people doesn't start a loop.

A message counts as asking something when its own text includes a question mark
or one of these phrases: "can you", "could you", "would you", "will you", "let
me know", "let us know", "lmk", or "please" followed by send, confirm, review,
reply, advise, share, check, or call. Quoted earlier messages, signatures,
links, and forwarded text don't count. These rules read English only, and a
statement such as "See you Saturday!" starts nothing.

Each person has their own loop, and all addresses saved on one person count as
that person. Every address across your accounts counts as you, along with every
address linked to your own person. Mail between your own accounts never starts
a loop.

A loop keeps the age of its oldest unanswered question. For example, if Alex
asks "Can you send the contract?" on Aug 20 and sends "Thanks!" on Oct 18, the
loop still starts on Aug 20. Loops don't expire, no matter how old they are.

## What answers a loop

A real reply from the person you are waiting on answers the loop, including a
reply from a `support@` or `info@` address or one that only copies you. A reply
from someone else doesn't. Your own reply answers a request only when the person
who asked is among its recipients; forwarding the thread to a colleague leaves
the request waiting on you.

These messages neither start nor answer a loop:

- A bare acknowledgement with no file attached. It is 60 characters or fewer,
  has no question mark, and contains only words such as thanks, thank you, thx,
  ty, many thanks, got it, noted, received, ack, ok, okay, cheers, perfect, or
  great, or emoji such as 👍 or ✅. "Great, thanks!" leaves the loop open, while
  "Sounds good." answers "Does 3pm work?".
- Automatic replies, including your own out-of-office reply.
- Mailing-list and bulk mail, calendar invitations, and mail from no-reply
  addresses.
- A message with no text of its own and no file, such as a reply that only
  quotes yours.
- Drafts.

A message deleted at the provider stays in your archive and still counts.

## Mark a loop done or snooze it

Pass the message ID from `msgvault loops list` to clear, snooze, or reopen a
loop:

```bash
msgvault loops done 4521
msgvault loops snooze 4521 --until 48h
msgvault loops snooze 4521 --until 2026-12-01
msgvault loops reopen 4521
```

- `done` hides the loop's questions for good.
- `snooze` hides them until `--until` passes. Pass a duration such as `48h`, a
  date (midnight local time), or an RFC3339 time.
- `reopen` removes the done or snooze decision from one question.

Decisions belong to questions rather than to the conversation. A new question
from the same person brings the loop back after its own 24- or 72-hour wait,
and an older question imported later does the same.

Both `done` and `snooze` check the conversation again before saving. If the
person answered in the meantime, the command fails with
`<id> isn't an open loop.`

A loop can gain a question after you list it. To act only on the questions you
saw, pass the item's `question_message_ids` from `msgvault loops list --json`:

```bash
msgvault loops done 4521 --questions 4521,4530
```

Decisions follow their questions when duplicates or accounts are merged. If two
copies of a question carry different decisions, done wins over snooze, and the
later of two snoozes wins.
Promise decisions for the absorbed person do not move to the survivor.

## Use loops from an assistant

An MCP assistant connected as the owner can call `list_open_loops`. When started
with `--allow-loop-writes`, it can also mark loops done, snooze them, or reopen
them, with your approval on each call. See
[Open loops in the MCP guide](chat.md#open-loops) for the tools and their
parameters.

## Use loops from the HTTP API

You can also list loops, mark loops done, snooze them, and reopen them through
the HTTP API. See the [HTTP API reference](../api-server.md#open-loops) for the
routes and the [CLI reference](../cli-reference.md#loops) for every command
flag.

Only the owner can use loops. Delegated agent tokens and remote clients can't.

## Limits

- **Large archives take more than one request.** Each request reads at most
  1,000 messages it hasn't seen before, oldest conversations first, and saves
  what it learned. If it stops early, the list notes that more history remains
  (`coverage_incomplete` in JSON). Run the command again to continue, or select
  **Check more** in the **Details** card under **People**. The same thing
  happens when a request runs out of time.
- **Unreadable messages are counted, not hidden.** If a stored email can't be
  parsed, the list reports how many it skipped, because a reply in one of them
  may have answered a loop.
- **A reply must land in the same conversation.** If Alex answers at another of
  your accounts, that reply sits in a different conversation, and the loop stays
  open until you mark it done.
- **Chats have no headers to check.** A bot or short-code sender that asks
  something starts a loop. Mark it done to clear it.
- **Email threads and direct chats only.** Group chats, channels, and meetings
  are skipped.

## See cited commitments

Commitments are optional.
Enable `[people.sweep.commitments]` in [configuration](../configuration.md#commitment-extraction).
Use `msgvault person provider consent --commitments` to see the provider,
source dates, and what the request discloses. Repeat with `--yes` to consent
to sending conversation text from both sides of verified direct chats and
email in Full conversations. Promises from Cold conversations are hidden until
the conversation is Full again. Discovery follows each conversation's tier when it scans, so after a Cold conversation becomes Full, its earlier messages in the window are not rescanned and complete promise coverage does not include them. To scan them, change `window` in `[people.sweep.commitments]`, which restarts discovery. The request includes the full eligible message text within the configured byte limit, For email, leading quoted history and whitespace are removed and embedded quoted history is masked. Chat messages are sent as stored, including any quoted text. Messages that exceed the byte limit are skipped until they fit within the configured limit. Each cited quote is limited to 2,000 runes.
Changing provider source dates or the commitment window restarts recent discovery while keeping saved decisions. Raising the byte limit retries skipped messages without rechecking messages already processed. While messages wait for a higher limit, the person page marks promise coverage incomplete and counts them.
The profile must allow sensitive `conversation_text` sources. Check the grant
with `msgvault person provider status`. Use `msgvault person provider revoke`
to revoke both the ordinary inference and commitment grants for the profile.
Revoking commitment consent stops future extraction; saved promises remain available to the owner, and the person page shows promise discovery as paused.
Deleting a message erases the quotes of promises it supported. Merging accounts keeps saved promises and their decisions, including promises cited in a copy the merge hides as a duplicate; the copies of one promise list and are decided as one.

Your own promises from email count only when the message is in a Sent folder or has Gmail's SENT label. Discovery reads Sent evidence when it scans a message, and a Sent label added later does not trigger a rescan. Promises owed to you are found in chats only, not email, because an email From address can be forged. This is a current limit.

Cited promises appear under **Promises you made** and **Promises to you**.
Each row links to the quoted message. See the [person facts CLI reference](../cli-reference.md#person-track-tiers-provider-sweep-and-facts) for claim kinds
and freshness. A due date is a calendar date in the configured activity timezone. Open promises remain visible as their evidence ages; evidence older than 90 days is marked stale. Unsupported claims leave the list. If a message edit changes a quote so it can't be matched to the original, rediscovery can list it as a new open promise. The same can happen when an account merge hides the decided copy and an edit to the surviving copy moves an unchanged quote.

The same message can anchor multiple promises and a reply loop. Run `msgvault loops list --include-closed --limit 200` to find done or snoozed promises that you can reopen, adding `--promise-offset 200` for the next page.

```bash
msgvault loops done c12
msgvault loops snooze c12 --until 48h
msgvault loops reopen c12
```

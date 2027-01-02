---
last_edited: "2026-12-24"
title: Searching
description: Find archived messages by words, meaning, account, conversation, or message type.
---

Run `msgvault search` to find archived email, chats, calendar events, and meeting transcripts. Keyword search works without an embedding provider. Combine words with filters to narrow the list, then run `msgvault show-message <id>` to read a message. You can also use the `show` alias, and pass `show <id> --body-only --strip-quoted` for a shorter reading view.

| What you want to find | Where to search |
|---|---|
| Words in a message or its subject | `msgvault search "quarterly report"` |
| A topic, even with different wording | [Vector or hybrid message search](/docs/usage/vector-search/) |
| Text Docbank extracted from a mirrored attachment | [Docbank document search](https://msgvault.io/docs/configuration/#search-document-text-through-docbank) |
| An image or video by its visual content | [Visual attachment search](/docs/usage/vector-search/#visual-attachment-search) |
| A person by their curated profile | [Semantic person search](/docs/usage/people/#find-a-person-by-what-you-remember) |
| An attachment with a misspelled filename | [Opt-in filename suggestions](#filename-suggestions) |

Message search does not look inside extracted document text or attachment pixels. Those use separate indexes and setup steps.

In newer `main` builds, default searches exclude `cold`, `stub` and `skip`
rooms. Use `msgvault search --mode fts --include-cold "query"` or the
`include:cold` query operator for their retained text. This broadens lexical discovery only; explicit
message and conversation details remain readable. Web Explore and its saved
views cover full conversations only, so they refuse `include:cold`. See
[conversation archive tiers](../configuration.md#conversation-archive-tiers).

## Filename suggestions

When you only remember roughly how an attachment filename is spelled, person file lookup can suggest close matches:

```bash
msgvault person files 42 --filename 'quaterly report' --fuzzy-filename --mime-family pdf
```

Start with the existing person's ID. The command keeps that person's identity bindings, applies any direction, date, and MIME-family filters you pass, and labels each match as `exact`, `prefix`, or `typo`. Suggestions do not bind or merge people.

You must pass `--fuzzy-filename` explicitly. Without it, `--filename` acts as a literal substring filter, and message search, document search, and visual search keep their existing meaning. Suggestions run only in the metadata lane, default to 20 results, and do not paginate.

A candidate-limit notice warns that results may be incomplete, including when the list comes back empty. A warming-index error means background maintenance has not finished preparing suggestions yet, and newly added or renamed attachments can be missing until that maintenance catches up. See the [CLI reference](../cli-reference.md#typo-tolerant-filenames) for flags and output, and [search ranking](../architecture/search-ranking.md#filename-suggestions) for matching, freshness, and bounds.

## Basic usage

```bash
msgvault search <query>
```

!!! note
    Sync populates the full-text search index (FTS5) automatically. When the daemon starts, it looks for messages missing from the index, fills them in the background, and preserves completed work across restarts while keeping indexed messages searchable. Automatic backfill does not refresh stale content in entries it considers complete or repair malformed SQLite search tables. To fix those problems, run `msgvault rebuild-fts`, which discards and rebuilds the full index. Search queries the current index and warns about incomplete results only for a known gap or rebuild, including a queued rebuild; a completeness check alone stays quiet. See the [CLI reference](../cli-reference.md#search) for details.

## Find conversations

On newer `main` builds, group keyword results to see which conversations
mention a topic, even when one thread has many replies.

```bash
msgvault search "quarterly report" --group-by conversation --limit 10
msgvault search "quarterly report" --group-by conversation --offset 10 --json
```

Search still returns individual messages by default. With grouping, each
conversation appears once, ordered by its newest matching message, undated
last. The ID, subject and excerpt come from the best-ranked match, which can
be older. When an excerpt is unavailable, the row shows that message’s
stored preview. Pass the ID to `msgvault show-thread <id>`.

Full-text ranking uses [the archive backend’s scoring rules](../architecture/search-ranking.md).
Ties, filter-only searches, OR queries and searches without a full-text
index use the newest match, breaking date ties by higher message ID.
JSON keeps the representative’s `sent_at` and adds `newest_at`, the `DATE` value.

`DATE`, `MESSAGES` and `WITH` cover every message in the conversation that
search can show, matching or not. `DATE` is the newest message’s date, so it can
be out of order. `WITH` lists senders and To/Cc recipients, with you last if
you sent a message.
Two people with the same display name can appear separately.
Each page groups all matches, so broad queries can take longer even with a
small limit. A large thread can also return a long list of participants.
Vector and hybrid searches do not support grouping. If nothing matches,
remove `--group-by conversation` before trying `--mode hybrid`.

## Search metadata

The TUI's Fast search, MCP `search_metadata`, and HTTP `/api/v1/search/fast` search subjects, snippets, participant addresses, names, phone numbers, and names captured on individual recipient occurrences. They exclude message bodies. Each free-text term is a literal substring, and multiple terms use AND semantics and may match different fields or participants. Matching ignores letter case and accents as described in [Search operators](#search-operators), and treats `%`, `_`, and `\` as literal characters. On PostgreSQL, free-text terms ignore case only, so type accents as stored.

Grouped message views, such as Senders and Labels, search snippets when they use the analytics cache. When they read SQLite or PostgreSQL directly, they use the full-text index, which doesn't include snippets.

For broad metadata searches on SQLite, msgvault uses separate FTS5 trigram indexes to find candidates, then checks the original substring predicates. That preserves infix, phrase, punctuation, and participant matches without pulling in body-only results. Date, address, and conversation scopes keep their existing scoped query paths and avoid enumerating a global candidate set for common terms. Source-only scopes can still use the trigram indexes. Very common terms can still take substantial work.

Archive initialization builds and backfills these indexes once, which can take time on large archives. They add disk space for trigram entries without storing a copy of the indexed text. SQLite triggers keep them current as metadata changes, adding work to imports and metadata updates. Initializing without FTS5 disables their maintenance, while initializing with FTS5 rebuilds them before indexed search resumes.

Terms shorter than three Unicode characters, terms containing NUL or invalid UTF-8, and archives without usable indexes fall back to the substring scan. If a caller cancels a combined request, it fails rather than returning results without their count or stats. PostgreSQL always uses the substring scan, under its statement timeout.

## Search operators

msgvault supports a local subset of Gmail-like search syntax.

Sender names, subjects, attachment filenames, and labels match in any letter case, with or without Latin and Greek accents, including in exclusions.
For example, `from:zoe` finds Zoë, and `subject:cafe` finds Café.

`ё` also matches `е`, `ø` matches `o`, `đ` matches `d`, `ł` matches `l`, `ß` matches `ss`, and full-width letters and digits match ordinary ones. Accents in other scripts still count: `и` doesn't find `й`, and `か` doesn't find `が`. Full-text message body search is unchanged. On PostgreSQL, non-`UTF8` databases match by case only, and `UTF8` databases without ICU fold Latin accents only.

| Operator | Description | Example |
|---|---|---|
| `from:` | Sender name, address, or domain | `from:alice@example.com`, `from:"Alice Example"` |
| `to:` | Recipient address | `to:bob@example.com` |
| `cc:` | CC recipient | `cc:team@example.com` |
| `bcc:` | BCC recipient | `bcc:admin@example.com` |
| `subject:` | Subject text | `subject:meeting` |
| `label:` | Gmail label | `label:INBOX`, `label:SENT` |
| `list:` / `list-id:` | RFC 2919 List-Id literal substring | `list:announce.example.org` |
| `received:` | Exact address that received inbound mail | `received:work@example.org` |
| `account:` | Exact account of received mail, sent mail, or a calendar event | `account:work@example.org` |
| `has:attachment` | Has attachments | `has:attachment` |
| `filename:` | Attachment filename literal substring | `filename:"budget plan.pdf"` |
| `before:` | Before date | `before:2024-06-01` |
| `after:` | After date | `after:2024-01-01` |
| `older_than:` | Relative date | `older_than:7d`, `2w`, `1m`, `1y` |
| `newer_than:` | Relative date | `newer_than:30d` |
| `larger:` | Minimum size | `larger:5M`, `100K` |
| `smaller:` | Maximum size | `smaller:1M` |
| `message_type:` | Stored message type | `message_type:teams`, `message_type=calendar_event` |
| `conversation_id:` | Local conversation ID | `conversation_id:123` |
| `include:cold` | Include retained history from `cold`, `stub` and `skip` rooms (lexical search only) | `include:cold release` |

Newer `main` builds refuse these Gmail operators instead of searching for them as text:

| Gmail operator | Use instead |
|---|---|
| `is:`, `in:`, `category:` | A Gmail label, such as `label:UNREAD`, `label:INBOX`, or `label:CATEGORY_UPDATES` |
| `older:`, `newer:` | `before:`, `after:` with a date, or `older_than:`, `newer_than:` with an age such as `1y` |
| `size:` | `larger:` |
| `deliveredto:` | [`received:`](#find-mail-by-the-address-that-received-it) with a confirmed address |
| `rfc822msgid:`, `header:` | No equivalent |

To search for the literal text, quote it, as in `"is:unread"` or `-"in:spam"`. In a shell, add single quotes around the query, and put `--` before a leading `-`: `msgvault search '"is:unread"'` or `msgvault search -- '-"in:spam"'`. If the text contains an apostrophe, escape that too. In bash or zsh, write it as `'\''`: `msgvault search '"deliveredto:o'\''neil@example.com"'`.

Bare words and `"quoted phrases"` run a full-text search across message subjects and bodies.

### Quotes, dates, and pasted addresses

- Curly quotes (`“annual plan”`, `‘annual plan’`, `„annual plan“`), angle quotes (`«annual plan»`), and paired single quotes (`'annual plan'`) work like straight double quotes, including after a filter such as `subject:`. Paired quotes keep `subject:'2026 | budget'` together as one phrase. Apostrophes inside words and unmatched single quotes stay literal, as in `O’Neil` or `the '26 plan`.
- Write dates as `YYYY-MM-DD`. Slash dates work only when they have one reading: `after:20/05/2026` is May 20, while `after:02/05/2026` could be February 5 or May 2 and returns an error.
- `after:` includes its boundary and `before:` excludes it. A plain date means midnight UTC, while search tables show mail and chat dates in your [display time zone](../configuration.md#activity). In New York, an email sent June 30 at 8:15 PM shows as June 30 but matches `after:2026-07-01`. To search a local date, give both boundaries as RFC3339 times with your UTC offset. This finds mail from June 30 in New York:

  ```bash
  msgvault search "after:2026-06-30T00:00:00-04:00 before:2026-07-01T00:00:00-04:00"
  ```

  Use the offset in effect at each boundary, since daylight saving time changes it.
- `from:`, `to:`, `cc:`, and `bcc:` accept an address pasted from a mail header, such as `from:"Example, Alice <alice@example.com>"`, and ignore a comma or semicolon at the end. The display name can contain `@`, as in `from:"@alice <alice@example.com>"`. Use one address per filter. To exclude two senders, write `-from:alice@example.com -from:bob@example.com`.

### Words and symbols that don't combine terms

Every word must match already, so leave out `AND`. msgvault searches for an unquoted `AND`, `OR`, or `NOT` as an ordinary word, doesn't group words in parentheses or braces, and shows a warning with the form to use:

- For `annual AND plan`, use `annual plan`.
- For `annual NOT draft`, use `annual -draft`.
- For `annual OR yearly` or `{annual yearly}`, use `annual | yearly`.
- For `subject:(annual plan)`, use `subject:annual subject:plan`.

Vector and hybrid searches in the CLI don't show these warnings.

### Exclude terms and filters

Prefix a word, `"quoted phrase"`, or filter operator with `-` to exclude matching messages:

- `-label:SPAM`, `-from:alerts@example.com`, `-has:attachment`, `-subject:digest`, and other supported filter operators exclude messages that match that operator.
- `-word` and `-"exact phrase"` exclude messages matching that text term or phrase.
- Repeated exclusions are combined with AND, so `-label:SPAM -label:TRASH -draft` excludes messages matching any of those terms.
- Hyphenated words such as `co-op`, standalone `-`, and `--flag` stay literal text terms. To search for a literal word with a leading hyphen, quote it as `"-word"`.
- `include:cold` is a scope modifier and cannot be negated.
- In the CLI, pass `--` before any query that starts with `-` so the CLI does not parse it as a flag (for example `msgvault search -- -label:SPAM -draft` or `msgvault search --json -- -label:SPAM`). Shell quotes preserve spaces for multi-term queries such as `msgvault search 'project -label:SPAM -draft'`, but quotes are stripped by the shell and do not prevent flag parsing when the query itself starts with `-`.
- Negated-only queries such as `-label:SPAM` or `-draft` work in full-text and metadata searches. Vector, hybrid, and exact body-only searches still require at least one positive free-text term.

List-Id matching ignores case and treats `%`, `_`, and `\` literally. If a value contains spaces, quote it, for example `list-id:"Example Announcements"`. Repeating `list:` or `list-id:` uses AND semantics, requiring every supplied substring to appear in the stored List-Id.

### Find mail by the address that received it

Several confirmed addresses can deliver into one archive source, for example work@ forwarding into a personal Gmail. Use `received:work@example.org` to find inbound mail that address received, including forwarded mail whose visible To shows a list or Bcc. Use `account:work@example.org` to also include sent mail from that address and calendar events from that calendar.

- Confirm the address for its source first with `msgvault identity add` or identity discovery. Both operators take one exact address; letter case is ignored, while dots and plus suffixes are not.
- msgvault picks one account per message from its delivery headers, then its confirmed To/Cc recipients, then the source's own mailbox. If two confirmed addresses tie, the message gets no account and neither operator matches it.
- `received:` excludes sent copies, drafts, and calendar events. A message counts as sent when the provider filed it under Sent or Drafts. In a source without a Sent folder, such as an mbox or PST import, a message from a confirmed address with no delivery headers or confirmed recipients also counts as sent.
- `--account` selects a whole archive source. `account:` matches only messages attributed to that address, so mail forwarded into a personal source matches `account:work@example.org` and does not match `--account work@example.org`.
- Repeating one operator matches any of the values; combining both requires both to match.
- Mail archived by an older version fills in on the source's next sync or import. For a file import you do not run again, run [`msgvault repair-derived`](../cli-reference.md#repair-derived).
- Confirming or removing an address updates the messages it affects before the command returns. If that update is interrupted, the running daemon or the next sync finishes it, and Explore lists each source with waiting messages alongside a Retry option.
- Both operators work in full-text, vector, and hybrid search.

In the TUI account picker and the Web UI's Explore account filter, a source whose confirmed addresses split its mail lists each address under it, plus an **Unattributed** entry for mail that no confirmed address claims. The **Unattributed** entry also appears while older mail is still waiting for repair. MCP tools accept the same entries as their `account` argument: the keys that `get_stats` lists (`identity:...` or `unattributed:...`). A source's own address or display name, in any letter case, still selects that whole source, while any other confirmed address selects the mail attributed to it on every source. If several sources share an address, [pass `source_id`](chat.md#accounts-that-share-an-address) to pick one.

Delivery headers are routing hints rather than proof that you own an address, and attribution never lets msgvault send from it. The [design record](https://github.com/kenn-io/msgvault/blob/main/docs/internal/received-as-identity-design.md) lists the headers and the order msgvault trusts them in.

### Find messages you sent or received

In newer `main` builds, `from:me` finds messages you sent. `to:me`, `cc:me`, and `bcc:me` match your confirmed identities in the corresponding field.

- If messages are missing, confirm your address or phone number with `msgvault identity add`. All four filters check identities from every account. `from:me` also includes chat messages the app marked as yours. Gmail and IMAP mail counts only when its From address is confirmed, even if it is in Sent. If an address was merged into a contact with a different primary email, confirm that primary address too.
- Like `from:<address>`, `from:me` goes by the From address, which a sender can forge, so a forged message can appear in the results.
- To find a sender named "Me", use their address or a longer part of their name.

### Domain search

`from:` matches full email addresses exactly, domains as described below, and other values as literal substrings of the sender's name, address, or phone number. Every repeated `from:` value must match. On SQLite archives with metadata search indexes, sender fragments of at least three Unicode characters use those indexes instead of scanning every sender row; shorter fragments fall back to a full sender scan. On SQLite, when the search words, the dates, or both leave fewer than 2,048 messages, `msgvault search` checks the sender on only those messages instead, unless an index shows that the sender itself has fewer than 2,048.

In newer `main` builds, `from:`, `to:`, `cc:`, and `bcc:` also match the email address saved on a message when the person has no main email address. For example, a Chatwoot contact first seen in a WhatsApp inbox may later write to an email inbox. Only messages with the saved address match. Vector and hybrid search do this only for `from:`.

A full address after `to:`, `cc:`, or `bcc:` matches only that mailbox, ignoring letter case. `to:ann@example.com` does not match `joann@example.com`. In vector and hybrid search, a value that is neither a domain nor a dotted name matches part of an address, so `to:ann` finds both.

The `from:`, `to:`, `cc:`, and `bcc:` operators recognize bare domain names with common TLDs. For example, `from:example.com` matches all messages from the `example.com` domain, but not from `mail.example.com`. For uncommon TLDs, add an explicit `@` prefix, such as `from:@brand.pizza`.

A dotted name can look like a domain, so these values also match the whole part of an address before the `@`. For example, `from:wei.wu` finds `wei.wu@example.com` and `bob@wei.wu`, but not `x.wei.wu@example.com`. To match only the domain, use `from:@wei.wu` or the same form with `to:`, `cc:`, or `bcc:`. For example, `to:@wei.wu` excludes `bob@wei.wu.com`.

## Match any of several searches

Put `|` between complete searches, for example `alpha beta | gamma`, to match messages containing both `alpha` and `beta`, or containing `gamma`. Full-text search includes body matches, while MCP `search_metadata` matches metadata only. Spaces bind before `|`, and an unspaced pipe such as `a|b` stays literal text.

To search for a literal pipe, quote it as `"a | b"`, `'a | b'`, `subject:"a|b"`, or `label:"a|b"`. Every branch must contain search criteria, and a leading or trailing ` | `, such as `| foo` or `foo |`, returns an error. A query can have up to 8 branches, and OR results sort by date. DuckDB search needs direct access to SQLite to run pipe OR; its scanner fallback cannot run these queries.

Pipe OR works in CLI `--mode=fts`, Web Explore full-text search, TUI fast and deep search, MCP `search_metadata`, HTTP message search and aggregates, and search-based deletion staging. Texts, including TUI Texts mode and the `/api/v1/text/*` endpoints, keep pipes as literal text. Vector, hybrid, semantic, and exact body-only search also read pipes as text. TUI semantic search reports invalid filters instead of searching for them as plain text.

See [staged deletion with MCP](https://msgvault.io/docs/usage/chat/#staged-deletion-via-mcp) for search modes, supported sources, skipped matches, and selection limits.

Message aggregates and general statistics default each alternative to email unless that alternative sets `message_type:` or `account:`. For example, `invoice | message_type:sms subject:receipt` counts email invoices and SMS receipts. Explicit message-type or account scopes apply to every alternative, and search-result statistics use the search's message-type scope.

## Examples

```bash
# Search by sender
msgvault search from:alice@example.com

# Search by domain (bare domain with common TLD)
msgvault search from:example.com

# Uncommon TLD requires explicit @ prefix
msgvault search "from:@brand.pizza"

# Subject search
msgvault search subject:meeting

# Date range
msgvault search "after:2024-01-01 before:2024-06-01"

# Messages with attachments
msgvault search has:attachment

# By label
msgvault search label:INBOX

# By mailing list (both aliases are equivalent)
msgvault search 'list:"<announce.example.org>"'
msgvault search 'list-id:announce list-id:example.org'

# Combined filters
msgvault search "from:boss@company.com has:attachment after:2024-01-01"

# Exclude a label, sender, and text term
msgvault search 'quarterly report -label:SPAM -from:digest@example.com -draft'

# Leading-hyphen queries require -- before the query
msgvault search -- -label:SPAM -draft
msgvault search --json -- -from:digest@example.com

# Full-text search
msgvault search "quarterly report"

# Search within one archived conversation
msgvault search "conversation_id:123 budget"
```

`conversation_id:` takes the positive local conversation ID shown in message metadata, not the provider's thread or room ID. It works with keyword, vector, and hybrid search; vector and hybrid queries still require free text.

### Search one copy of overlapping chats

If you imported a Telegram Desktop export and also sync Telegram through Beeper, search returns both archived copies of most messages. msgvault does not merge the two copies.

To search only one source, pass its identifier or display name from `msgvault list-accounts` to the [`--account` filter](#account-and-collection-filters).

To pick one copy of specific chats:

1. Find the candidate chats:

   ```bash
   msgvault find-chat "Example Group" --json
   ```

   Each result includes a `conversation_id`, along with `source_type` and `source_identifier` to show which source it came from. `find-chat` answers immediately even while an import or another daemon operation holds the archive. A matching title does not prove two results are the same chat, so check their messages if you are unsure. If `has_more` is true, raise `--limit` (up to 100), narrow the name, or pass `--source-id`.

2. Search the copies you chose. Repeated `conversation_id:` filters match any of the listed conversations:

   ```bash
   msgvault search 'conversation_id:41 conversation_id:52 budget' --mode fts --json
   ```

   When using `|`, repeat the filters in each alternative, because an alternative without them searches the whole archive.

Picking the export leaves out newer messages that only Beeper has, while picking Beeper leaves out older history that only the export has.

## Repair existing archives

Fresh email ingest indexes `List-Id` automatically. For messages archived by an older msgvault version, preview the offline backfill first and then apply it:

```bash
msgvault repair-list-ids
msgvault repair-list-ids --apply
```

The default dry run reports what would change without modifying the archive. Passing `--apply` writes the repaired values from stored raw MIME and marks derived analytics stale for the normal rebuild path. Neither mode contacts the provider.

## Account and collection filters

In multi-account archives, pass `--account` to limit results to one account, or `--collection` to search every member account in a named collection:

```bash
msgvault search "quarterly report" --account work@company.com
msgvault search "quarterly report" --collection Work

# List all messages for an account or collection (no search query needed)
msgvault search --account work@company.com
msgvault search --collection Work
```

You cannot pass both flags together. Collection filters work in full-text, vector, and hybrid local search modes.

PostgreSQL full-text search splits punctuation into ordered word pieces within a single field. For example, `both@exam` finds `both@example.com` in a subject, sender, recipient, or body, including late matches in long fields, and the final piece can match a prefix. After an upgrade, the daemon starts a resumable rebuild of older PostgreSQL search entries; searches for email addresses, hosts, versions, and phone numbers can miss results until that finishes. The rebuild keeps importer-provided search terms stored in the archive.

Body search keeps punctuation pieces in order within its bounded scan.

SQLite FTS ranking is weighted to better match PostgreSQL-backed search behavior, so subject and body weighting should feel more consistent across local tools. The rankers are still different; see [Search Ranking Across Backends](/docs/architecture/search-ranking/).

## Source-deleted messages

By default, search excludes messages deleted from their source account. You can include that retained local history explicitly in full-text search:

```bash
# Only messages deleted from their source account
msgvault search "quarterly report" --deletion-scope deleted

# Active and source-deleted messages
msgvault search "quarterly report" --deletion-scope any
```

Accepted values are `active` (the default), `deleted`, and `any`. This scope applies to source deletion (`deleted_from_source_at`); rows hidden internally by deduplication are never returned. It works only with `--mode fts` because the vector index intentionally covers active messages only, and vector and hybrid search reject non-active deletion scopes instead of returning incomplete results.

To make one of these the default, set `default_deletion_scope` in the [`[search]`](../configuration.md#search) section of `config.toml`:

```toml
[search]
default_deletion_scope = "any"
```

An explicit `--deletion-scope` flag overrides the configured default. Vector and hybrid searches ignore the configured default and stay active-only.

Gmail incremental sync records History API deletion events. When the saved history cursor expires, msgvault reconciles deletion metadata only after an unfiltered, unlimited snapshot of the complete mailbox succeeds. A regular `sync-full` result, including one narrowed by a query, limit, or date range, is not treated as proof that omitted messages were deleted. In either path, the archive keeps the message and raw MIME data and updates only its source-presence metadata.

HTTP clients can pass the same values as `deletion_scope` on `GET /api/v1/cli/search`.

## Filter by person or domain in the Web UI

A **Person** or **Domain** filter in the Messages workspace applies before the search limits its candidates, in **Full text**, **Semantic**, and **Hybrid** modes. Full text considers the 10,000 most recent matches, so with a Person filter it considers that person's 10,000 most recent matches, however old they are.

- **Person** matches messages the person sent or received, and conversations they belong to, under any of their linked identities.
- **Domain** matches the exact domain of a sender, recipient, or conversation member.

When you search from a person's or domain's own page, that person or domain still applies after the limit, so older matches can be missing. Search in Messages with the filter instead.

## Filter by message type

One archive can hold email alongside Google Calendar events, Microsoft Teams and Discord messages, text messages, calls, voicemails, Messenger imports, and Signal imports. To narrow a search to one or more kinds, use the `message_type:` operator or the repeatable, comma-separated `--message-type` flag:

```bash
# Only Google Calendar events
msgvault search "standup" --message-type calendar_event

# Only Microsoft Teams messages
msgvault search "message_type:teams incident review"

# Only Discord guild messages
msgvault search "release planning" --message-type discord

# Only SMS/MMS text messages
msgvault search "dinner" --message-type sms --message-type mms
```

Valid built-in values are `email`, `google_chat`, `calendar_event`, `meeting_transcript`, `sms`, `mms`, `rcs`, `whatsapp`, `signal`, `imessage`, `teams`, `discord`, `fbmessenger`, `instagram`, `facebook_comments`, `instagram_comments`, `instagram_mentions`, `facebook_messages`, `instagram_messages`, `synctech_sms_call`, `google_voice_text`, `google_voice_call`, `google_voice_voicemail`, `beeper`, `chatwoot`, `slack`, `inline`, `matrix`, `telegram`, `line`, `x_dm`, `tiktok_export`, `linkedin`, `irc`, and `feed_item`. `message_type:email` also matches legacy rows whose type is empty because older msgvault versions created them before that column existed. Messages from the [message import API](/docs/usage/message-import/) carry the type their sender chose, such as `bookmark`, so `--message-type` accepts any type made of lowercase letters, digits, and underscores and rejects other values.

HTTP search supports the same scoping through the `message_type` query parameter. In MCP, add a `message_type:` operator to a `search_metadata`, `search_message_bodies`, or `semantic_search_messages` query; `find_similar_messages` takes a `message_type` parameter.

## JSON output

Add `--json` for machine-readable output:

```bash
msgvault search from:alice@example.com --json
```

## Search spoken words

Run `msgvault media search "quarterly numbers"` to find matching recording transcripts as their visible messages. A shared recording returns each live message occurrence. Add `--person 7 --direction from_person` to limit results to recordings from one person, or add `--json` for IDs, origin, plain excerpts, timing, coverage, and optional `filename`, `containing_title`, and `occurred_at` fields.

By default, media search uses lexical retrieval through your configured Docbank integration. It searches the full allowed population within [the API scope limits](https://github.com/kenn-io/msgvault/blob/main/docs/api-server.md#media-transcript-search). Pass `--mode semantic` to find transcripts that say the same thing in different words, or `--mode hybrid` to combine meaning and keywords. Set [`recording_search_profile`](../configuration.md#send-stored-audio-to-docbank) to the Docbank profile that embedded your transcripts; without it, hybrid falls back to keywords with `semantic_unconfigured`. If Docbank has no embeddings for the transcripts, the result reports `semantic_unavailable` alongside keyword matches.

An empty recording result proves no match only when coverage is complete and `partial=false`. Recording search requires Docbank's source-selected search contract, and older servers report search unavailable. See [the CLI reference](https://github.com/kenn-io/msgvault/blob/main/docs/cli-reference.md#media-search) for flags, [the API contract](https://github.com/kenn-io/msgvault/blob/main/docs/api-server.md#media-transcript-search) for coverage fields, and [Messages search](../web-ui.md#recording-matches) for browser recording search and its Person filter. Run `msgvault show-message <message_id>` to read a result in context.

## Search mirrored attachment text

Media search also returns a separate `attachments` list of matches in text that Docbank extracted from mirrored attachments. Docbank detects document formats from file contents, so PDFs with a generic or empty MIME type and text formats such as JSONL count toward the search scope. The scope covers mirrored files except those declared as audio or video. Docbank searches all text it can extract from those files, including image OCR and generated image-understanding renditions. Generated descriptions and possible meme meaning are model interpretations; they do not establish the sender's beliefs, endorsement, or intent. Configure and consent to the appropriate image processing profile in Docbank first.

Each matching file links to every visible message that holds it. An empty attachment list means no match in extracted text, though files awaiting extraction may still contain the words. When more than 4096 mirrored files are in scope, msgvault searches them in batches of 4,096 and interleaves results by their position within each batch, so ordering across batches is approximate. Set `document_profile` in the [attachment mirror configuration](../configuration.md#mirror-stored-attachments-to-docbank) to request text extraction in Docbank, and add a Person filter to narrow the scope. Attachment errors and truncation appear beside that list, and truncation means more items may match, including when Docbank limits filename-only candidates. `--limit` applies to each list independently.

Run `msgvault media search "project approval" --mode semantic` to search by meaning, or `--mode hybrid` for meaning and keywords. Set [`attachment_search_profile`](../configuration.md#mirror-stored-attachments-to-docbank) to an existing Docbank profile with processed and embedded files. Docbank owns conversion, embeddings, ranking, and query-provider consent. Matches found only through semantic retrieval can have an empty excerpt, while their message and file IDs still identify the carrying attachment.

See the [API contract](../api-server.md#media-transcript-search) for attachment mode, delivered-version coverage, fallback, errors, and batching. Use `media search` for text Docbank has extracted from mirrored attachments.

## Read matches and conversations

Pass `--snippet` to add a context column without changing the default table. SQLite uses a full-text index excerpt when one is available, while other backends and semantic searches use the stored message preview. Snippets break on Unicode character boundaries. JSON output keeps `snippet` as the stored preview, adds optional `match_snippet` for SQLite query-specific context, and includes available attachment names, attachment counts, and `conversation_id`.

```bash
msgvault search 'project filename:budget' --snippet
msgvault search 'filename:"budget plan.pdf"' --json
msgvault show 42 --body-only --strip-quoted
msgvault show-thread 7
```

`filename:` matches case-insensitive literal substrings, including `%` and `_`, and searches filenames rather than document contents. Repeating it requires every value to match an attachment on the message.

`show-thread` takes a message ID as the conversation anchor, shows up to 100 archived messages in chronological order, strips quoted history from email, and reports truncation on stderr. Raise `--limit` up to 500, use `--offset` for later pages, or add `--json` for structured output; see the [CLI reference](../cli-reference.md#show-thread) for the exact contract. The shorter reading view preserves complete URLs and uncertain wrapped headers.

## Semantic and hybrid search

The same `msgvault search` command supports semantic search when the selected local daemon or remote server has `[vector]` configured with an embedding endpoint. Pass `--mode vector` for pure semantic search, or `--mode hybrid` to fuse BM25 and vector ranking. See [Vector Search](/docs/usage/vector-search/) for setup, initial embedding, and incremental update workflows.

Choose `fts` (the default) when you know the words or an exact phrase, `vector` when you remember the meaning but not the wording, and `hybrid` when both clues matter. Vector and hybrid search require a usable active embedding generation on the selected daemon and reject `include:cold` (HTTP 400 `include_cold_lexical_only`). Filter-only queries use FTS. Over HTTP, `GET /api/v1/search?mode=auto` runs hybrid search when ready and falls back to FTS in the same response otherwise (including for `include:cold`); see [API search modes](../api-server.md#get-apiv1search).

```bash
msgvault search 'how did we decide the project budget after:2026-01-01' --mode hybrid --snippet
msgvault search 'project approval from:sender@example.com newer_than:90d' --mode hybrid --explain
msgvault search 'planning the next release after:2026-01-01' --mode vector --sort date
```

Hybrid search assigns keyword scores as follows:

- **Words are optional.** A message gets a keyword score if it contains any of your words, and rare words count for more. `when does parcel 91234 arrive?` can find a message that contains only `parcel 91234`.
- **Common words are skipped.** Words such as "a", "is", and "the" count only when your query has no other words.
- **Quoted phrases stay together.** For `"annual plan" budget`, a message gets a keyword score for "annual plan", "budget", or both. "The plan is annual" alone doesn't match.
- **Whole words in the subject rank higher.** A subject containing one of your words or phrases gets a [boost](../configuration.md#vectorsearch).

Hybrid search can still return a message without your words or phrase when its meaning is close. To require them, use `--mode fts`.

`after:` and `newer_than:` narrow candidates before semantic ranking. Passing `--sort date` displays the retrieved vector or hybrid page newest first; it does not select the newest messages from the entire archive. Increase `--limit` to consider more ranked hits. Leave `--sort` unset to preserve ranking.

Keyword results are newest first. Pass `--sort relevance` to put the best match first, so a message with your words in its subject usually comes before a newer one that only mentions them. Searches with ` | `, searches with only filters, and archives without a full-text index stay newest first.

```bash
msgvault search 'annual plan' --sort relevance
```

When a first-page FTS query with free text finds nothing and hybrid is usable, search suggests `--mode hybrid` on stderr while keeping JSON stdout parseable.

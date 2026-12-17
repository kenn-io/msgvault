---
last_edited: "2026-12-16"
title: Changelog
description: Release history for msgvault
---

All notable changes to msgvault, grouped by release.

## Unreleased

## 0.28.0
<small>2026-12-16</small>

Archive CalDAV calendars, GitHub activity, Parcel deliveries, bridged WhatsApp chats from Matrix, and local exports from Signal, Instagram, Google Chat Takeout, WhatsApp text, and WeeChat IRC. Browse a unified Timeline in the Web UI, TUI, CLI, API, and MCP; read phone-style chats as bubbles, mail threads as conversations, and Explore results as conversation cards; and wake Gmail, IMAP, and Beeper syncs within seconds of new messages. Granite 30M becomes the built-in search-by-meaning model, large SQLite archives skip redundant cache work and load People, Domains, and search pages faster, and related CLI commands now sit under noun groups with recovery hints and distinct exit codes.

[GitHub release](https://github.com/kenn-io/msgvault/releases/tag/v0.28.0) ·
[All changes since 0.27.0](https://github.com/kenn-io/msgvault/compare/v0.27.0...v0.28.0)

### Upgrade notes

- **The archive upgrades on first start.** Upgrading adds triggers and indexes, unescapes existing Gmail snippets and conversation previews, tracks deferred Gmail MIME repairs, and adds record links. Older msgvault binaries refuse upgraded SQLite archives; upgrade the daemon and any embedded `pkg/archive` readers together. Archives with cold chat rooms run a one-time people-data migration on first open, which can make the first start slower on large archives.
- **Existing analytics caches rebuild once.** Cache updates for Explore people and domain totals and domain pages trigger one automatic cache rebuild after upgrading.
- **Built-in search by meaning moves to Granite 30M.** Setups on the stock built-in Nomic settings migrate in the background at startup while the existing Nomic index keeps answering searches. Setups with active people-search consent for Nomic stay on Nomic until you revoke consent (`msgvault person provider revoke --semantic-embeddings`), restart the daemon, wait for Granite to become active, and grant consent again (`msgvault person provider consent --semantic-embeddings --yes`).
- **Grouped CLI commands.** Related commands now sit under noun groups such as `source slack add`, `import mbox`, `draft reply`, and `account list`. The previous flat command names continue to work with a deprecation notice on stderr.
- **Notion syncs upgrading from v0.26.0 or older.** Archives that still carry a version-1 Notion meeting sync cursor run a full rescan on the next sync without losing archived meetings; pending transcript retries from the old cursor are dropped.

### New features

- `msgvault import-messages` can store local files with a message: a line may list `attachments`, read only from the messages file's directory or `--attachments-root`.
- `msgvault meetings context --format srt|vtt`, `POST /api/v1/meetings/context`, and the `get_meeting_context` MCP tool export one archived meeting's transcript as SRT or WebVTT subtitles, with cue times measured from the recording start and speaker labels on each cue. Export needs a known recording start and complete transcript timing, and daemon API schema 5.66.0 or newer.
- Single-message reads report a [sender class](configuration.md#sender-class):
  whether a message with verified sender authentication came from a saved
  contact, an address you have sent mail to, or neither, with that
  relationship also shown on its own.
- The MCP `get_message_records` tool includes the message's
  [sender authentication](configuration.md#sender-authentication) verdict, so
  an assistant reading an order or reservation can see whether the sender's
  domain passed DMARC at your pinned mail server.
- Person fact claims now show whether each claim is a fact, event, or preference, and whether its evidence is fresh, stale, or expired. `msgvault person facts claims` adds `KIND` and `STATUS` columns, and the Directory claim history shows the same values. A claim stays fresh while its newest supported evidence is less than 365 days old for facts, 7 days for events, and 90 days for preferences. Every claim expires at its end date.
- `[email_push] imap_source_ids` opts scheduled IMAP sources into a read-only INBOX IDLE listener that starts the existing sync as soon as the server reports new mail, instead of waiting for the next cron run. The enabled schedule keeps covering other folders and missed changes, and servers without IDLE fall back to it.
- Person profiles and observed-contact reads report a
  [sender relationship ceiling](usage/people.md#read-sender-relationship-ceilings):
  whether an address is bound to a saved person, is one you have sent mail to,
  or neither.
- [Sync Telegram on a schedule](usage/telegram.md#sync-on-a-schedule): set
  `enabled` and `schedule` under `[telegram]`, and the daemon runs
  `sync-telegram` for you.
- `msgvault import-whatsapp --format text` imports unpacked per-chat WhatsApp TXT exports with explicit `--chat-id`, `--chat-type`, `--date-order`, and `--timezone` assumptions, optional `--me` sender matching for outgoing messages, and optional `--media-dir` attachments.
- Preview draft recipients and lint with `--validate-only`, and refuse saves with lint errors using `--strict`. See [draft lint and validation](usage/chat.md#draft-lint-and-validation).
- Import extracted Google Chat Takeout parts (DMs, Spaces, and attachments) with `msgvault import google-chat --me <email> <part-dir>...`.
- `[[email_push.gmail]]` entries let scheduled Gmail sources wake their existing incremental sync from Gmail Pub/Sub Pull notifications while keeping the enabled cron schedule as the fallback.
- `[beeper] events = true` lets the daemon wake the scheduled Beeper sync from live Beeper WebSocket events while keeping the configured cron schedule as the polling fallback.
- Added opt-in native MCP Events (`[mcp_events] enabled = true`) for `msgvault.messages.changed` webhook wakeups on individual conversations when new or updated recent messages appear. Writable owner MCP transports advertise the capability on modern sessions (`2026-07-28+`) and send content-free Standard Webhooks signed HTTPS pings so clients can read `list_changes` with their own cursor without polling.
- Import retained Instagram inbox JSON exports and available media with `msgvault import instagram --account <handle> --self-name "<name>" <export-dir>`.
- Ranked relationships include each saved person's ID, keep-in-touch cadence, and last-contact channel. `POST /api/v1/relationships`, the MCP `list_relationships` tool, and the Web UI's **Keep in touch** filter under **People** (sorted by **Closest**) narrow the ranking by `overdue`, `due` (within 0–3660 UTC days), `no_list`, or `unknown`.
- Import IRC channels and private messages from WeeChat logs with
  [`msgvault import weechat`](usage/text-messages.md#import-weechat). Each
  network becomes an account, and a growing log directory can be imported
  again without duplicates.
- Add per-person and per-address contact delivery policies (`draft_only` default, explicit `send_allowed` approval with optimistic revision checks and audit trail) and send admission enforcement (`WithDeliveryAdmissionContext` / `ExecuteDeliveryContext`), exposed via `msgvault person {read,set,clear}-delivery-policy`, owner-only `/api/v1/people/delivery-policy/{read,write}` routes, and opt-in MCP tools (`--allow-delivery-policy-writes`).
- Check retained attachment files and thumbnails with `msgvault attachment verify`. Bounded text and JSON reports distinguish verified bytes, missing or damaged storage, policy omissions, and unfinished checks, with continuation for large archives.
- Archive GitHub issues, pull requests, and discussions your account participates in, and follow later replies and dated state changes.
- MCP clients can review and undo person merges. `list_person_merges` and `get_person_merge` read a person's merge history and one merge's participants, review candidates, splits, and moved rows (500 rows per call). With `--allow-person-merges`, `decide_person_merge_candidate` accepts or rejects a conflicting attribute value, and its approval shows the current, survivor, and absorbed values; `split_person_merge` moves absorbed participants back out into a new person. Both writes need client confirmation and an exact person ETag, and over HTTP also need `--http-allow-writes` and protocol `2026-07-28` or newer.
- Archive CalDAV calendars, such as Fastmail or Nextcloud, read-only with `msgvault source caldav add` and `msgvault source caldav sync`, configured under `[[caldav]]` and scheduled by the daemon. Events appear in `calendar events` with your other calendars, and events deleted on the server stay archived and marked deleted. See [CalDAV calendars](usage/calendar.md#caldav-calendars).
- Add `msgvault message send` to send text, one file, or both to an archived Beeper chat. Sending is owner only and requires the source's `[[beeper.drafts]]` grant, draft lint without errors, and a contact delivery policy that admits the chat: it must be an archive-verified direct route to one person whose person-wide policy is `send_allowed`. Every other chat is refused with `draft_required` before Beeper is contacted. Sends are posted once and never retried.
- Import Signal readable exports, including available media, with
  [`msgvault import signal-export`](usage/text-messages.md#import-signal-export).
- Owner MCP clients can stage exactly the messages they reviewed: `explore_deletion_selection` returns native rows and the selection inputs, and `stage_deletion` accepts that `selection`. Before staging, the client must confirm a prompt showing the query, filters, mode, selected rows, exclusions, counts, and sample message IDs. Staging still writes only a local manifest. Requires a daemon that advertises selection staging and an MCP session with writes enabled, over stdio or HTTP protocol `2026-07-28` or newer.
- MCP tools to read person fact claims, evidence, decisions, and pins, and (with `--allow-person-fact-writes` or `serve --mcp-allow-person-fact-writes`) to set pins and person tracking after confirmation.
- `msgvault timeline`, `GET /api/v1/timeline` (API schema `5.89.0`), and the MCP `timeline` tool return a bounded day, relationship (`--with`), or anchor (`--around`) view over archived messages, meetings, linked transcripts, open loops, briefs, and daily notes. Delegated tokens require `message.read` and also require `calendar.event.read` to include meetings, upcoming events, `evt:` anchors, or `get_meeting_record` open targets.
- Add owner-only [person cards](cli-reference.md#person-card) across the HTTP
  API (`GET /api/v1/people/{ref}/card`), CLI (`msgvault person card`), and MCP
  (`get_person_card`) with bounded JSON/Markdown output, dated citations, ranked
  follow-ups, recent meetings, and explicit gaps.
- The Web UI has a **Timeline** workspace, and `msgvault tui` has a Timeline mode. Both show a day, one person, or the entries around a message or meeting, and open each entry in the existing message, conversation, people, and meeting readers. The Web UI keeps the tab, date, person, and anchor in the URL. Timeline mode in the TUI needs a daemon that serves `GET /api/v1/timeline`.
- Add `msgvault deletion purge` to permanently remove selected messages from a local SQLite archive by `--label` (optionally scoped with `--source-id`) or explicit `--ids`, with `--dry-run`, `--json`, per-source breakdowns, synced-source protection (`--include-synced`), pre-delete SQLite backup, `VACUUM`, and attachment cleanup.
- In the web app, **Show as: Conversations** shows search results as cards, like a messaging app: the person or group, the time, the message text, the source, attachments, and an unread dot on email your mail provider reports as unread. The reader opens beside the cards. A chat without a name of its own takes the name of the person on the other side.
- In the web app, WhatsApp, iMessage, SMS, Signal, Telegram, Messenger, and other phone-style chats open as a chat: bubbles grouped by sender and day, your messages on the right, and photos, files, and voice notes inside the bubbles. Media that was never archived shows as a tile that says so. Slack, Discord, Teams, mail, and meetings keep the existing cards.
- Import transactional records and link related messages in both directions.
- Archive Parcel delivery scans and link dispatch emails by tracking number.
- List and manage relationship types, read a person's relationships and network, and create, update, or delete relationships from MCP. Writes require `--allow-relationship-writes` (`serve --mcp-allow-relationship-writes`) and per-call confirmation, and refuse edits if the relationship changed since the assistant last read it.
- Archive bridged WhatsApp chats from a `mautrix-whatsapp` bridge with `sync-matrix` by setting `whatsapp_bridge_db` under `[matrix]`. Senders resolve to phone numbers and messages keep their WhatsApp IDs so chats merge with existing `import-whatsapp` history. See [WhatsApp through mautrix-whatsapp](usage/matrix.md#whatsapp-through-mautrix-whatsapp).

### Improvements

- MCP `get_message` with `include_segments: true` labels Outlook history in HTML-only replies as quoted, and returns ranges for messages that have HTML but no stored text instead of `unsupported_format`. See [Available Tools](usage/chat.md#available-tools).
- Group related CLI commands under noun groups (`source <provider> add|sync`, `import <format>`, `export <target>`, `draft <action>`, `account <action>`, `deletion <action>`, `attachment <action>`, `cache <action>`, `database <action>`, `diagnose <target>`, `repair <target>`, `fts rebuild`, `show`, `thread show`, `chat find`, `domain list`, `label list`, `sender list`, and `message tags`). Previous flat command names keep working as hidden aliases with a one-line notice on stderr, and new daemons accept both spellings. See [command grammar and compatibility](cli-reference.md#command-grammar-and-compatibility).
- Add recovery hints (`hint: <next step>`) and distinct exit codes (`2` usage, `3` invalid value, `4` not found, `5` not initialized, `6` conflict, `7` unavailable/auth) on CLI failures, with a structured JSON error line on stderr when `--json` is requested. See [error recovery and exit codes](cli-reference.md#error-recovery-and-exit-codes).
- Telegram sync records usernames. A person's username goes to the person's contact details, with earlier usernames kept as history. A public group's or channel's username goes to the chat's metadata.
- Scheduled Apple Messages imports on an unchanged archive and an unchanged `chat.db` no longer re-read every archived message to confirm the database is the same one. An import still refuses, before writing, any `chat.db` that conflicts with an archived message. An archive written since the last check gets one full check, and an import that processes no message skips recomputing conversation stats. PostgreSQL archives keep the full scan. Upgrading adds triggers and bumps the archive schema version to 66, so older msgvault binaries refuse the upgraded archive.
- Authenticated API callers (owner API key, remote client key, agent grant, and browser session) now use per-credential rate-limit buckets (default 100 req/s, burst 200) instead of sharing the 10 req/s per-IP unauthenticated bucket, configurable under `[server]` (`rate_limit_rps`, `rate_limit_burst`, `auth_rate_limit_rps`, `auth_rate_limit_burst`). Unauthenticated requests, failed credentials, and session logins keep the strict per-IP limiter.
- Change feed, media search, and visual coverage scan guards now key per-caller limits on the authenticated credential and enforce server-wide concurrency caps with brief queue waits.
- The daemon HTTP client now honors `Retry-After` on HTTP `429` across all replayable requests instead of only `GetCLIMessage` and recorder imports.
- Add to task in a host app that embeds the web UI now writes a message link the host can open, and the web UI opens a message link the host pushes into an open tab.
- In the web app, errors loading a conversation, message, file list, file preview, job status, identity list, or contact conflicts now offer **Retry**. Formatted mail that can't be shown also offers **Show plain text**, failed mail and contact syncs and meeting exports label their button as a retry, and **Retry** on a failed search index build runs the build again.
- When **Sync now** in CardDAV settings reports archive-wide binding conflicts, **Show conflicts** lists them, with each participant, the people it matches, and why, without changing any binding.
- The terminal app's empty mail screen names `msgvault add-account`, and Semantic search that's turned off names `msgvault setup providers`.
- Publishing a contact with automatically added details from the Web UI shows **Review changes** in the pop-up with the contact card and an **Approve and publish** button, in place of terminal commands.
- Importing a mail file from a path that doesn't exist now says the file can't be found instead of showing a system error, and the file location example matches your operating system.
- Keep unfinished task and issue text and person-page notes when you close a dialog, change people, or reload.
- In the terminal app, press `r` to retry a failed list or message load, attachment action, message save, deletion staging, or brief command. Retrying a brief rejection never rejects a newer brief than the one on screen. After a failed brief generation, the overview reloads any brief the daemon saved, and `r` warns that generating again may charge twice.
- `POST /api/v1/people/{id}/brief/reject` accepts an optional `version`, so a client rejects only the brief it showed and gets `409 person_brief_version_changed` when a newer one replaced it.
- TUI Settings, People inference controls, and Codex setup (once a profile is selected) offer `R` to restart msgvault after a change that needs a restart, including a foreground `msgvault serve`. Running syncs stop, and unsaved edits must be saved or discarded first. When msgvault is back, Settings shows "msgvault restarted." and you keep your place. If the restart fails, Settings shows the manual restart steps. The open TUI decides at launch whether to offer semantic search and keeps results it already loaded, so Settings also says to relaunch it.
- The built-in search-by-meaning server now uses Granite 30M. Standard built-in Nomic setups migrate automatically at startup while their existing index keeps serving searches. Setups with active people-search consent for Nomic keep that model; to move, revoke consent with `msgvault person provider revoke --semantic-embeddings`, restart with `msgvault daemon restart`, and wait until search has moved to Granite (`msgvault embeddings list` shows it active). Then review the consent details with `msgvault person provider consent --semantic-embeddings`, check that they name Granite, and grant consent with `msgvault person provider consent --semantic-embeddings --yes`. Custom and remote providers stay unchanged. For very long messages, meaning search indexes roughly the first 31,000 characters; keyword search still finds the rest.
- Settings → Search by meaning offers Overview's **Turn on** row, so built-in search starts there without filling in an endpoint.
- Importing a mail file now accepts a path starting with `~/`, and **Look in Downloads** lists ZIP files beside `.mbox` and `.pst` files.
- People, Domains, and domain pages load faster on large archives when the machine has memory free: unless `analytics.query_memory_limit` is set, daemon analytics queries now get a quarter of available memory (512 MB to 16 GiB) instead of a fixed 512 MB.
- Common full-text searches through `/api/v1/search` and the web app return recent matches faster. Searches return newest matches first above 10,000 matches, and the web app explains when its search is limited to the 10,000 most recent matches.
- Explore opens people and domain groups faster on large archives, and domain details load faster. Existing analytics caches rebuild once to add the new totals.
- When Messages, Files, a conversation, or an opened file fails to load, the Web UI shows what went wrong and an error code, with a button to act on it and **Copy details**.
- Settings shows each category in a card, with labels on the left and controls on the right.
- Inside a host app's tab, the account picker on Messages and Files moves from Filter to the sidebar, in place of the msgvault name.
- Domain pages and domain queries load faster on large archives. Existing analytics caches rebuild once for schema version 46.
- Set the Telegram sync schedule and chats in **Settings > Sources > Telegram** in the Web UI. Choose chats from the chats msgvault already archived, or click **Refresh chat list** to load the other chats of your Telegram accounts. The settings write `[telegram]` in the daemon's `config.toml`.
- A Telegram broadcast channel that `[telegram] chats` lists now syncs without `channels = true`. `channels` now applies only when `chats` is empty.
- In the web app, a folded mail in a thread shows whom it went to and the first words the sender wrote, without trailing quoted history. An open plain-text mail folds trailing quoted history and recognizable signatures while keeping inline replies visible, and Outlook reply history now folds like Gmail quotes. Between two mails the thread shows the pause, such as "3 days later", and a second mail of yours after two days or more without a reply reads as a follow-up.
- Add `msgvault person create --github <login>` to create a person from a public GitHub profile. The person is bound to the lowercase `github` participant, and the profile's name, company, blog, and public email seed the card as unapproved values. The lookup uses the daemon's configured GitHub token (`[github] token_file`, `token_env`, or `MSGVAULT_GITHUB_TOKEN`). It works with GitHub sync disabled and leaves the sync setting unchanged. See [Create a person from a GitHub profile](usage/github.md#create-a-person-from-a-github-profile). A company that matches several organizations is left out. Add it with `msgvault employment add --person <id> --organization <id>`.
- Connect to Kata on the same Mac or Linux computer without entering an address, and create the default project when needed.
- Refreshing SQLite analytics after a message edit or deletion can write less data to disk by reusing unchanged cache files.
- Large chat rooms classified as `cold` no longer supply names, emails, provider IDs, or facts to identity suggestions, enrichment, person sweeps, person facts, or person vectors. When a room switches between Cold and Full, msgvault rebuilds that room's person facts, briefs, match suggestions, and chat context.
- Mail lists, `GET /api/v1/messages` pagination, and PostgreSQL Slack page inserts run faster on large archives. `GET /api/v1/messages` no longer recounts the whole archive on every page (sender-restricted agent grants still count every message), and PostgreSQL Slack syncs batch page inserts into transactions of at most 50 messages.
- Upgrading from v0.26.0 or older with a version-1 Notion meeting sync cursor now runs a full rescan on the next sync without losing archived meetings; pending transcript retries from the old cursor are dropped.

### Bug fixes

- Full analytics cache rebuilds no longer discard the entire build when the conversation policy revision advances mid-build. Instead, the builder reconciles only the policy-dependent datasets in staging against the new revision before publishing, and logs both expected and live revisions if publication is rejected.
- **Connect Google** in Contacts settings now works in an app window that blocks pop-ups: Google's consent page opens in the system browser and returns to `http://localhost:8089/callback`, and an **Open sign-in page** link reopens it while settings waits.
- The daemon answers requests right after it starts again on SQLite archives with a long history of failed syncs. The check for sources that keep failing no longer reads every completed sync once per failed one, and it runs in the background instead of before the API server starts.
- Attachment search in `msgvault media search`, `GET /api/v1/media/search`, and MCP `search_media` now scopes unscoped searches to the Docbank mirror folder in a single request instead of listing every delivered version locally and chunking 4,096-ID fences sequentially, and starts Docbank's remote timeout after local SQLite lookups so large attachment mirrors fit inside the search budget.
- `GET /api/v1/media/search` no longer acquires the daemon's serial operation gate while keeping its same-origin loopback check and rate limiter, so transcript and attachment search stay available during long-running archive operations. Non-streaming CLI busy waits now stop after one minute with the running operation's name and elapsed time, and MCP `search_media` returns `operation_in_progress` immediately when the daemon is busy.
- The sidebar's sync status shows **Running** for the whole Web mail-file import, lists the file in its menu, and updates once the import ends on any page.
- SQLite archives now set `PRAGMA journal_size_limit` to 64 MiB on every connection and attempt a truncating WAL checkpoint after syncs and on a 15-minute daemon check whenever the `-wal` file reaches 256 MiB, so long-lived WAL spikes shrink without waiting for daily maintenance. Daily SQLite maintenance also waits longer per checkpoint attempt (5 seconds) and retries five times across about 100 seconds.
- The daemon's failing-source monitor refreshes immediately only after failed scheduled runs instead of after every scheduled sync, and uses a new partial index (`idx_sync_runs_failed_order`) so checks skip completed sync history. Adding this index bumps the archive schema version to 68, so older msgvault binaries refuse the upgraded archive.
- Search now supports Gmail-like `-` negation for free-text terms (`-word`, `-"phrase"`) and filter operators (`-label:`, `-from:`, `-to:`, `-subject:`, `-has:attachment`, date/size/type/account filters, and others) across CLI, HTTP API, Explore, MCP, TUI, and vector/hybrid search, instead of silently treating `-op:value` as text or matching `-word` positively.
- The terminal Settings field list now uses the space left by a status or restart notice, so more fields show at once instead of half the panel sitting unused below a short detail block. The list height follows the selected field's detail, and long validation hints, option lists, and credential sources now wrap in the detail block instead of running off the edge. Long descriptions still truncate.
- Scheduled and post-import analytics cache builds no longer re-extract `message_records` from every mail body when attachments change or when staleness triggers a full Parquet rebuild. Committed `message_records` are kept for unchanged emails, and only new emails or messages with journaled body, attachment, message-fact, or conversation-title changes are re-scanned. Explicit `msgvault build-cache --full-rebuild` still re-extracts all email records from scratch.
- Analytics cache builds print progress before scanning `message_records` (and include that scan in `Total`), and log the reason whenever a full rebuild or full `message_records` re-extraction runs.
- `import-emlx`, `import-whatsapp`, and `import-imessage` now accept `--no-build-cache` so multi-account scripts can skip per-import refreshes and run `msgvault build-cache` once at the end.
- Restore search by meaning from Settings when a saved provider fails to start.
- Settings → Search by meaning shows "Using the shared search server" with the switch on and the provider fields read-only while the shared server is in use, instead of an off switch and blank fields. Saving a custom provider that's missing its endpoint or model now names the missing field.
- Unescape HTML entities (such as `&#39;`, `&amp;`, and `&quot;`) in Gmail message snippets once at sync time instead of storing them escaped, and backfill existing Gmail snippets and conversation previews during archive schema upgrade so CLI JSON, MCP, search, and the Web UI show plain text. This one-time migration bumps the archive schema version to 69, so older msgvault binaries refuse the upgraded archive.
- A mailbox added from **Add source** in the web app (IMAP, Gmail, or Microsoft) now gets the daily sync schedule, without a restart, so new mail keeps arriving. Its row in Sources shows the next sync time and **Sync now**. Adding a mailbox again that has no schedule gives it one; a saved schedule, including one turned off, is kept.
- A Gmail account whose first full sync stopped partway now resumes it on its next scheduled sync or Sync now, instead of failing.
- Unschedulable sources (Beeper sources awaiting re-anchor, or sources excluded by config or omitted from a configured allowlist) no longer count toward `failing_sources` or keep `/health` in `degraded`. They now appear separately in `attention_sources` and report `"status": "needs_attention"` when no scheduled source is failing.
- Beeper re-anchor skip logs, `/api/v1/sources/status` (`sync_unavailable_hint`), `msgvault daemon status`, and the Sources panel now include both recovery paths: `msgvault sync-beeper reanchor --account <id>` when the account still exists, and `msgvault update-account --source-id <id> --history-only` when it is gone.
- Gmail message repair rejects MIME parsing that loses content before replacing the archived snapshot. MIME audits report such stored originals as inconclusive even when their partial projections match.
- Gmail MIME audits accept empty attachment parts omitted by ordinary sync or local attachment restoration. Conflicting stored occurrences and missing nonempty parts remain visible.
- Subject filters now match accented and Greek uppercase subjects correctly in SQLite, including exclusions.
- PostgreSQL semantic search now accepts embedding models with 2,001 to 16,000 dimensions, including 4,096. It compares full vectors without an HNSW index, which can take longer on large archives.
- Google Calendar sync now waits out quota pauses and honors longer `Retry-After` values instead of retrying within seconds.
- `msgvault search` adds a `STATE` column when results include `DRAFT`, `SENT`, `SPAM`, or `TRASH` labels, so you can tell drafts from sent messages without switching to JSON.
- `search --snippet` and `match_snippet` now prefer nearby matching text over tracking links in SQLite search results.
- People keeps checked rows when Back or Forward restores the same list.
- Attachment ZIP exports now reserve generated filenames before processing the next attachment, so colliding names keep getting unique suffixes and every exported payload survives extraction.
- Redirecting stderr from `msgvault search` no longer adds a temporary `Searching...` line or carriage returns to the results. Errors and index notices still appear.
- All-day overlap checks and relationship calendars now use the first real instant of each local day, even when daylight saving skips or repeats midnight.
- HTML and plain-text MIME parts with an unused boundary parameter no longer leave Gmail attachment repairs permanently pending when their content was decoded successfully. Stored originals and attachment bytes remain unchanged.
- CardDAV sync skips contact group cards; organization and location cards still import as contacts.
- Gmail sync no longer reports the same attachment-repair error on every run for messages whose MIME cannot be decoded. It records the repair as inconclusive once and retries when a newer MIME decoder ships.
- Settings waits for a People provider to finish saving before you can save
  another provider or apply other changes, even if you switch categories.
- The first message import now retries relationship-type seeding when another writer contends for the SQLite write snapshot.
- `export-eml` and the web app export now refuse messages without original email MIME.
- Importing a Gmail Takeout `.mbox` keeps each message's Gmail labels, such as Inbox, Sent, Important, Spam, and Trash. Import the same file again with the same address to add labels to mail that an earlier import brought in.
- Search keeps apostrophes inside words and filter values literal, so `from:O'Neil` matches the same messages as `from:"O'Neil"` without widening the query to body terms.
- Timeline now fills in after an import, in the web app and the terminal, without running a command. An open Timeline also picks up mail imported elsewhere. Opening it after a timezone change also starts the rebuild it needs.
`backup restore --overwrite` now refuses a destination home owned by another running daemon and holds that destination's exclusion locks through publication.
- Creating a subset now reports referenced attachment files that were left in the source home and documents that the subset copies attachment metadata, not those files.
- iCloud Contacts can now be a CardDAV write target even when iCloud omits
  delete permission from its discovery response. For an existing account,
  rerun `add-carddav --icloud` with the same connection name and settings to
  refresh permissions, then check your book roles with `carddav books`.
- Correct Explore daily counts and monthly activity when a time zone rolls back across midnight.
- Date-only loop snoozes start on the requested local date when midnight is skipped or repeated, and reject dates that did not occur.
- `merge-account` recognizes equivalent Beeper bridge names for WeChat, LINE,
  and X. If the networks conflict, the error lists the recognized names on
  each side.
- WhatsApp, iMessage, and Google Voice import date filters now use the first instant of the selected local day, even when a clock change skips midnight. The filters reject dates the local time zone skipped entirely.
- `msgvault family show` labels the account holding each copy and counts the
  messages shown that await indexing. If none of them await indexing, it
  warns when other unindexed mail in your sources could be related.
- MCP `query_sql` reports safe, actionable diagnostics for archive query failures and rate limits, including the retry delay when available.
- Importing an Outlook `.pst` file now preserves HTML message bodies stored as binary (`PidTagHtml`), and reports unreadable or oversized HTML bodies as import omissions rather than silently importing empty messages.

## 0.27.0
<small>2026-12-08</small>

Sync Telegram from your own account without an export, draft new Gmail
messages and forwards, and archive Gmail messages and Beeper chats from
msgvault. Text and photo search can move to a Kit embedding server with one
command, and PostgreSQL archive hosts can search messages by meaning.

[GitHub release](https://github.com/kenn-io/msgvault/releases/tag/v0.27.0) ·
[All changes since 0.26.0](https://github.com/kenn-io/msgvault/compare/v0.26.0...v0.27.0)

### Upgrade notes

- The CLI now works only with a daemon at its own version or newer. A local background daemon from an older release is replaced automatically, including one from another source build of the same release. A `[remote]` server or `--agent-url` daemon on an older release is refused before any archive request, so upgrade remote servers before or together with the CLIs that use them. Commands no longer fail one feature at a time with "requires daemon API schema" errors.
- The MCP tool `msgvault.skills` is now `msgvault_skills`. Update scripts, prompts, or allowlists that use the old name.
- CardDAV cards managed by msgvault that carry a retired inferred name, email, phone, or postal address now require review before publishing removes that detail. Existing values stay on the server until you approve the change.
- **The archive upgrades on first start.** Starting an upgraded daemon finishes
  pending archive upgrades in the background while serving health checks and
  saved messages; CardDAV sync and publishing pause until the upgrade finishes.
  On first start, the upgrade counts each account once, recovers missing
  attachment content hashes from stored filenames, erases quoted text left in
  person fact evidence by earlier deletions, and triggers one full analytics
  cache rebuild. Upgrade the daemon and any embedded `pkg/archive` readers
  together.

### New features

- Embedded PostgreSQL archives can index messages and search by meaning through the library API, honoring `WithSourceScope` for vector and hybrid search.
- Library hosts can rebuild message search after changing the embedding model.
- Visual attachment search can use Vertex or a Kit embedding service.
- `add-slack` accepts your own Slack browser session: an `xoxc-…` token with its `d` cookie, through `--cookie-file` or `MSGVAULT_SLACK_COOKIE`. Use it when you cannot create a Slack app in the workspace. The session archives your channel memberships and DMs. See [Browser session](usage/slack.md#browser-session).
- WhatsApp imports from Apple `ChatStorage.sqlite` now link text and URL replies to quoted messages in the archive. The next unfiltered import also fills in missing links for previously imported messages.
- [Skip Spam and Trash](configuration.md#accounts) when archiving a selected
  Gmail account. The setting applies to full sync, incremental sync, and
  recovery after Gmail History expires. It also applies when the first full
  sync registers the account from an existing token.
  Recovery updates labels on previously archived messages in those folders
  even if their original email data is missing.
- Move search by meaning and visual search to an embedding server with `msgvault setup providers --embedding-server URL --embedding-model MODEL --embedding-dimensions N`. After one confirmation, setup saves the settings, restarts the daemon, and rebuilds the moved indexes; semantic search is unavailable until they finish. Visual search moves only with `gemini-embedding-2` at 1024 dimensions, and stays on Voyage when Voyage indexes still GIFs. If a step fails, run the same command again.
- Owner MCP clients can inspect operation readiness and browse durable run history with `get_operation_status`, `list_operation_runs`, and `get_operation_run`.
- `msgvault version --json` prints the build record: version, full commit,
  build time, commit time, and who distributes the binary. Fields the build did
  not stamp are left out.
- [Refresh archived Gmail labels](cli-reference.md#refresh-archived-gmail-labels)
  with `msgvault sync-full <account> --refresh-labels`. It replaces the labels
  of messages already in the archive from Gmail's current state, without
  downloading their originals again or archiving mail the archive never held.
- Add Gmail, Microsoft, and IMAP mailboxes from Sources and watch their first sync.
- Restart msgvault from Settings after saving a change that needs a restart. If an API key protects it, sign in again after the restart.
- Set each mail account's schedule and import rules from its Sources panel, and choose whether to download remote email images in Settings.
- Owner MCP clients can check whether attachments have synced to the configured Docbank mirror with `get_docbank_attachment_status`.
- A source whose last three or more syncs failed now shows as failing. `/health` reports `degraded`, `msgvault daemon status` lists the source with its last error, and the Sources page shows how long it has been failing. Set `[sync] alert_command` to run a command when a source starts failing and when it stops. See [Sync failure alerts](configuration.md#sync-failure-alerts).
- `GET /api/v1/search` now accepts `mode=auto`, which runs hybrid search when vector search is ready and falls back to full-text search in the same HTTP 200 response with `mode: "fts"` and `fallback_reason` otherwise. Embedded `pkg/archive.Server` hosts can transition vector status in place with `SetVectorInitializing`, `SetVectorDisabled`, and `Archive.AttachEmbeddings`.
- Search by meaning follows an embedding server another app recorded for msgvault, when msgvault has no provider of its own. msgvault turns it on at its next start, rebuilds the index when that server or its model changes, and shows the server in Settings.
- Owner MCP clients can list message collections with `list_message_collections` and pass `collection` to message searches, `list_messages`, `get_message`, and `aggregate` to read only that collection's sources when the daemon advertises collection discovery. Semantic search spans all sources in a collection; keyword body search requires at most one source.
- [Import a mail file](web-ui.md#sources-and-sync-status) from the Sources
  page: give the location of a Google Takeout `.mbox` or Outlook `.pst` file
  and its email address, or pick one from **Look in Downloads**. A notice at
  the top of Sources shows the import's progress and summary, with **Cancel**
  while it runs. After a failure, reopen **Add source** to retry with the
  file and address still filled in.
- Track deletions in scanned IMAP folders when `sync.imap_skip_folders` excludes
  only Trash or Junk mailboxes. Messages deleted from scanned folders or moved
  into a skipped Trash or Junk folder now receive deletion marks and become
  eligible for `gc`, while memberships and labels from skipped folders remain
  untouched. On servers that advertise no `\Trash` role, every supported common
  Trash folder name retains deletion marks during sync, and fallback Trash or
  Junk names carrying `\All`, `\Archive`, `\Sent`, or `\Drafts` roles are not
  treated as discard folders.
- Import Reddit account-data CSV exports with `msgvault import-reddit` to search Reddit Chat, legacy private messages, and your own posts and comments. Repeated imports keep archived originals and add new records; links are kept without downloading media files.
- Let an MCP assistant page through person brief history and enrollment, and approve enrollment changes with `--allow-brief-writes` (`serve --mcp-allow-brief-writes`).
- Scope `msgvault person directory` and `msgvault person search` to current employees of one organization with `--organization-id`. `person directory` also adds `--organization`, `--category`, `--contact-state`, and `--limit`.
- Organization search (`msgvault organization list --query` and the browser) now matches current saved organization names (aliases, former names, legal names, and abbreviations) in addition to canonical names.
- Add the `list_organizations` and `search_semantic_people` MCP tools, and add `organization_id` to `list_directory_people`.
- Archive or unarchive a Beeper chat with `archive --message <id> --whole-chat`
  or MCP `archive_message` with `whole_chat: true`. Dry runs preview the chat
  state; sender-restricted grants cannot change whole chats.
- Move Gmail messages out of or back into the inbox with [`archive` and
  `unarchive`](cli-reference.md#archive-and-unarchive), or preview the change
  with `--dry-run`. The [HTTP API](api-server.md#message-archiving) supports
  the same operations.
- Limit delegated access to messages from selected From addresses
  with [`agent-token issue --incoming-sender`](cli-reference.md#restrict-incoming-senders).
  The restriction applies to message reads, Gmail archiving, and reply parents.
- Assistants can list archived calendar events with the `list_calendar_events` MCP tool and delegated `GET /api/v1/calendar/events` requests when granted `calendar.event.read`. Results are limited to the grant's calendar sources; without `verification.read`, subjects and attendee fields carrying verification codes (including codes identified from the event description or inherited series) are masked while unrelated meeting titles stay visible.
- Let an MCP assistant read existing enrichment provider policy. With `--allow-enrichment-settings-writes`, it can request approved changes to enabled state and numeric limits. See [write controls](usage/chat.md#write-controls) for HTTP requirements and provider limitations.
- [`draft-compose`](cli-reference.md#draft-compose) and
  [`draft-forward`](cli-reference.md#draft-forward) now work on Gmail sources,
  not only IMAP. Each draft starts a new Gmail thread and goes through the same
  managed lifecycle as Gmail reply drafts, so `draft-get`, `draft-edit` and
  `draft-delete` work on it. A forwarded draft keeps its attachments through
  edits. Delegated tokens with `draft.create` can compose Gmail drafts.
- Teams sync now keeps each connected call in a meeting chat as a meeting note, with its start time, length and participants. Meeting suggestions can then match the call to its calendar event, and the participants count as attendees. Run `msgvault sync-teams <account> --full` once to add calls from before this change.
- Teams sync now keeps the join link of each meeting chat in the conversation metadata as `join_url`. Existing meeting chats get the link on their next sync.
- [Sync text messages from your own Telegram account](usage/telegram.md)
  without an export or a bridge. msgvault signs in with a QR code, only reads
  from the account, and downloads only new messages on each run.
- Add your first Gmail, Microsoft, or IMAP mailbox from Messages on a new archive, with links to every other importer and a setup prompt for coding agents. IMAP setup fills in the server for Fastmail, iCloud, and Yahoo.
- Person briefs remember cited temporary events, show a follow-up question after the event date, and retire the question when later messages give an explicit outcome. Scheduled refreshes use the existing enrollment, consent, and budgets.
- [Connect CardDAV contacts to archived identities](usage/people-carddav.md#connect-cards-to-archived-identities) that share an exact email address or country-qualified phone number. Run `msgvault carddav bind-participants --dry-run` to preview matches, run it without `--dry-run` to link them, or pass `--undo` to remove automatic links.
- Compare live Gmail message IDs against archived IDs with [`msgvault diagnose-gmail-inventory --source-id N`](cli-reference.md#diagnose-gmail-inventory) to spot messages present only in Gmail or retained only in the archive, without running a sync or repair.
- Check stored full-text search documents against archived messages with [`msgvault doctor fts`](cli-reference.md#doctor-fts). The read-only check works on SQLite and PostgreSQL, supports paging with `--limit`, `--timeout`, and `--cursor`, and reports affected message IDs without printing message content.
- Read order, delivery, invoice, and reservation details embedded as schema.org markup in email with the MCP `get_message_records` tool. Parsing runs locally without sending the message anywhere.
- Read person attributes and attribute definitions over MCP, and allow edits with `--allow-attribute-writes`. You approve each previewed change, and the write stops if the current value changes before saving. Upgrade the daemon and any embedded archive readers together; numeric values stored before this release may already have lost their original formatting.
- Archive [Microsoft 365 and Outlook.com calendars](usage/calendar.md#microsoft-365-and-outlookcom) through Microsoft Graph with `msgvault add-calendar <email> --microsoft` and `msgvault sync-calendar <email>`. Events appear alongside Google Calendar events in `calendar events` and link to meeting notes by series UID.
- Sign in to [Microsoft contacts](usage/people-carddav.md#microsoft-contacts) from **Settings → Contacts** with a device-code link and copyable code, without opening a terminal.
- Archive [Notion](usage/meetings.md#notion-ai-meeting-notes) data-source meetings with their summaries, notes, and transcripts. Incomplete sections keep their saved text and retry later while other meetings continue syncing.
- Make [`msgvault person create`](usage/people.md#create-a-person), `POST /api/v1/people/create`, and MCP `create_person` retry-safe by passing `--if-exists return` (`if_exists: "return"`). When one saved person matches the supplied email or phone, msgvault returns that person unchanged with `ensure.status: matched_existing`.
- Let an MCP assistant inspect people sweep status and history, including a configured provider filter. With `--allow-sweep-writes`, it can also run a sweep with approval for each call; the approval names the provider, its fingerprint, and the run's limit. `person sweep run --person` now reconciles only that person, and `--if-fingerprint` refuses a run whose provider changed.
- `msgvault import-signal` archives direct and group chats from Signal Android backups decrypted by signalbackup-tools, including edits, replies, reactions, and attachments. See [Text Messages](usage/text-messages.md#import-signal).
- Archive stopped [Hex meetings](usage/meetings.md#hex) from a local folder or a remote recorder, including transcripts, notes, available participant evidence and optional separate audio tracks. Partial replacements preserve previously readable evidence.
- `msgvault import-messages <file.jsonl>` imports many messages in the message import API's format from one file.
- Agents with a `search.read` grant can follow the [message change feed](api-server.md#get-apiv1messageschanges) for their granted sources, over HTTP or with the MCP `list_changes` tool.
- Filter [Explore and saved views](web-ui.md#saved-views) by whether a Gmail,
  IMAP, or Microsoft message is in the provider Inbox and unread there, so one
  saved view can list unread Inbox mail across accounts. Microsoft messages
  archived earlier show Unknown until sync sees their state again, and mail
  merged in from another account shows Unknown.
  Reading a message in msgvault does not change its provider state.
- MCP owners can inspect CardDAV connections, books, sync runs and conflicts, and approve book-role changes, conflict resolution and unpublication. Sync and status can select a named connection when the daemon supports it. CardDAV writes require per-call approval, and a book-role change, conflict resolution or unpublication is refused if the roles, write target, conflict version or publication book it was approved against changed. Standalone `msgvault mcp` needs `--allow-carddav-writes`, plus `--http-allow-writes` for HTTP. Native `msgvault serve` needs `--mcp-allow-writes` and `--mcp-allow-carddav-writes` on `/mcp/writes`. Both HTTP paths require protocol `2026-07-28` or newer.
- Import LINE chats from an unencrypted iPhone backup with
  [`msgvault import-line <path>`](usage/text-messages.md#import-line). Text
  messages, senders, replies, groups, and rooms are archived; photos, files,
  stickers, calls, and system notices are counted and skipped because the
  phone's store holds no media bytes. Re-imports add only new messages.
- People profiles have a Pronouns field (up to 64 characters). If an archive already has a custom `pronouns` field, that field and its values stay intact and the system field appears as `Pronouns (system)`.
- `msgvault query` can count and group the order, delivery, invoice and booking records that email senders embed as schema.org markup, through a new `message_records` view. The cache rebuilds once after upgrading to add it.
- If you logged in to the Web UI with the API key, you can now end that browser session by selecting **Log out** in the sidebar.
- Call, message, or email a person from their page on touch devices.
- Exclude cold large chat rooms from default lexical search, analytics, SQL
  views, and message, contextual, and visual embeddings. Automatic
  classification stays opt-in through per-provider `max_participants`
  (`[beeper]`, `[slack]`, `[discord]`, `[teams]`) or
  `[[conversation_policy.overrides]]`, with
  `[conversation_policy] activity_window_days` keeping active rooms full. Cold
  rooms stay archived and readable, existing vectors for demoted rooms are
  hidden immediately and cleaned up in the background, and lexical search
  includes them with `msgvault search --include-cold` or `include:cold`.

### Improvements

- Inline syncs in all-chat mode read only the chats with new messages or a new title since the last run, so frequent scheduled syncs make far fewer requests to Inline.
- Move the Settings title into the category sidebar and place the refresh button beside Overview.
- Discord sync writes each fetched page of messages in one database transaction, so large imports run faster and put less load on PostgreSQL. If a page fails partway, none of its messages are kept and the next sync fetches the page again.
- The weekly Slack thread re-check fetches only threads that gained a reply since the previous re-check, instead of every thread in the conversation. On a busy channel this replaces hours of re-reading with a short pass.
- Account lists from `msgvault list-accounts`, MCP, and the API read each account's message counts from totals the archive keeps current on every write, instead of counting the archive's messages on each request. Lists stay fast on large PostgreSQL archives and right after a restart, and counts are never shown as pending or stale. The first upgrade counts each account once.
- People sweeps can give each extraction request a larger output budget with `[people.sweep] extraction_max_output_tokens` (default 4096, at most 32768). Raise it when a reasoning model's answers are cut off and the attempt fails. Keep `max_output_tokens_per_person` at least as large. See [People sweep inference](configuration.md#people-sweep-inference).
- In the Web UI reader, the "Task integration is disabled." notice below a message has a **Don't show again** action. Your browser remembers the choice; Tasks problems still appear, and **Settings → Connections** still sets up the integration.
- Incremental Discord, Beeper, and Slack syncs run faster and put less load on PostgreSQL and SQLite by indexing Discord snowflake ranges, batching catalog and existence checks, and skipping unchanged message and conversation metadata rewrites.
- Allow remote deletion from Settings → Advanced in the Web UI. The switch writes `[deletion] remote_enabled` to the daemon's `config.toml`, so `msgvault delete-staged` on that host can run without editing the file by hand.
- Slack syncs write each fetched page in one database transaction, so initial imports write several times less to disk. If a message fails, the page rolls back and the next sync fetches it again.
- In large archives, `has:attachment` first pages load about three times faster and text first pages show no clear change. Cached next pages take 30 to 40 ms longer for both search types.
- Syncs that stop without changing cached messages no longer force a full analytics cache rebuild.
- The first cache build after upgrading performs one full rebuild.
- Retrying an unchanged API message no longer adds sync history when the previous import completed. The next import after an interrupted run repairs the source's conversation counts.
- Reimport unchanged MBOX files with fewer sync history and label writes.
- Reimport all files in a multi-file ZIP so earlier files can pick up new messages and repairs.
- Group Web UI Settings into eight pages: **Overview**, **Appearance**, **Search by meaning**, **People**, **Connections**, **Contacts**, **Sources**, and **Advanced**. **People** now opens with People lookups, providers, and People sweep before the field catalog; **Advanced** holds server, logs, archive, and deletion settings.
- Filter `msgvault gc` with repeatable `--label` flags to purge only
  source-deleted messages carrying a matching label (case-insensitive exact
  match) while keeping other source-deleted messages in the archive.
- Start the daemon HTTP server and answer health and saved-message requests while archive upgrades finish in the background. CardDAV sync and publishing pause until the upgrade finishes, and the web app warns when saved results may be out of date.
- Build a missing people list from the app and open settings when search by meaning needs attention.
- Scheduled iMessage imports read only new messages after the first full read each day.
- People sweeps and person-scoped visual search look up a person's roles on
  only the messages in each batch. On large archives a batch could take tens
  of seconds; it now depends on the batch size, not the archive size.
- Slack, Slackdump, Beeper, Discord, and Teams syncs no longer stall other writers while they recheck rooms whose messages and members did not change. A sync rescans only the new messages in a room unless older messages, mentions, or the account owner's identities changed.
- Rescanning a chat room's history after an edit, a deletion, or a change to the account owner's identities no longer blocks other archive writes while the scan runs. The once-a-minute room policy check also stops rescanning every room that received messages since its last run.
- SQLite Telegram imports save messages in batches of up to 50. In a 14,000-message benchmark, import time dropped from 326 seconds to 119 seconds, about 2.7 times faster.
- Browser tabs in Messages show the opened email, thread, or meeting title. Messages recognized as verification or sign-in codes show "Verification message" as the tab title, keeping codes out of browser tab bars and history.
- On SQLite archives, `msgvault search 'from:<name>'` with part of a sender's
  name, address, or phone number now looks the text up in the archive's
  metadata search indexes instead of reading every sender row. Searches for
  an uncommon name no longer slow down as the archive grows. Fragments shorter
  than three characters still read every sender row.
- Speed up attachment searches in the Web UI and API on large SQLite archives.
- Sources says how many messages a mail sync or import left out, groups them by cause with examples, and keeps the source marked Partial until a later run brings them in.
- Dark host themes keep open rows and the current sidebar page highlighted.

### Bug fixes

- Slack syncs download large text files, such as a saved web page of several megabytes, that used to fail on every sync with `unexpected EOF`.
- Pin go-sqlite3 to v1.14.52 to address the reported daemon segfault during scheduled embedding ([msgvault#2329](https://github.com/kenn-io/msgvault/issues/2329)).
- Beeper sync now moves past attachments that the source reports no longer exist.
- A failed Beeper attachment download no longer holds back source freshness, as long as its pending marker was stored, nothing else in the run failed, and the run was not stopped early. The error is still reported and the file stays pending for `msgvault backfill-beeper-media`.
- Inline syncs wait and retry when Inline rate-limits a read, instead of failing and starting the next sync over from the first chat.
- Update DuckDB to v2.0.1 (`duckdb-go` v2.20001.0) so filtered `v_messages` queries on large archives no longer fail with an internal `dict-surviving join` error when an intermediate join spills ([msgvault#2337](https://github.com/kenn-io/msgvault/issues/2337)).
- Collapse the app sidebar while Settings is open, and restore its saved state when you leave.
- `msgvault person provider add` now works with OpenAI models. When OpenAI rejects the person-fact schema in strict structured-output mode, setup falls back to JSON object output, and msgvault checks the schema locally as before.
- `calendar events` no longer repeats a cancelled series from an invitation or
  imported `.ics` file as cancelled meetings with no end. A cancelled series now
  shows only its archived edited occurrences, the same as a cancelled Google
  Calendar series, and stops counting toward the recurring-series limit.
- Backups now include Slack and Discord attachments that older releases saved without a content hash. These were duplicate files whose original copy had since been removed, so no backup captured them. Upgrading reads each file's hash from its stored file name.
- An attachment marked as downloaded but saved without a content hash now shows as a failed download, so a later sync can fetch it again. Backups never captured these attachments.
- `msgvault backup create` no longer fails with "wal_checkpoint stayed busy" while the daemon is building the analytics cache. The daemon stops its cache builds for the freeze and restarts them afterward. If a cache build in another process keeps the archive open, the backup fails within 30 seconds and the error names it.
- IMAP sync no longer fails with `utf7: invalid UTF-7` on servers that support IMAP4rev2, such as Stalwart, when a folder name contains `&`.
- After you add an account, the suggested `msgvault sync-full you@example.com` command no longer starts with `--` before the address, so you can append flags such as `--limit 100`. The `--` still appears when an identifier starts with `-`; put flags before it in that case. The PowerShell version of that command now quotes the identifier, so PowerShell no longer splits it.
- A build from a GitHub release tarball, such as a Homebrew source build, now
  reports its full commit and the time of that commit instead of
  `commit: unknown`.
- Interrupted Slack syncs advance past consumed history pages instead of replaying the same page and re-draining completed threads when cancelled during a thread drain.
- Resume EML and Maildir imports after a mailbox is added or removed.
- Gmail full sync continues past empty message pages and fails on repeated page tokens in its message listings, including the Spam and Trash and snapshot listings used during recovery.
- Keep conversation counts accurate when an iMessage import is stopped.
- Repeated SyncTech backups leave unchanged messages untouched and report only new messages as added.
- Reimport a replaced Telegram export from the first chat, even when its size and modification time match the interrupted export.
- Preview an embedding server move before choosing people search retention and training postures.
- Background syncs continue from their newest completed run after the computer's clock is corrected.
- Email syncs on a large archive no longer stall for hours or days before fetching new mail. The text rebuild that runs at the start of a sync now reads each archived message once, instead of rereading the rest of the archive for every message.
- Running `msgvault add-beeper` again, for example to install a new token, no longer resets Beeper account names set with `update-account --display-name`. Only new accounts and accounts still using the default `Beeper <network>` name get the default.
- `find-chat` now answers while an import or another daemon operation is running. It used to wait until that operation finished.
- Slackdump imports report listed conversations whose folders are absent from the export.
- `sync-slack` and Sources name each channel Slack refuses to let the connected account read, and say to invite that account.
- Teams messages from one sender now stay under one participant when Microsoft's user lookup fails in one sync and works in a later one, so a sender filter finds them all. Senders already split this way are joined the next time a Teams sync finds their email.
- Reimporting reordered or extended MBOX exports adds only new messages, and identical copies (same MIME bytes) import once.
- Resumed MBOX imports reread the file or every ZIP member and skip mail already archived, so replaced exports retain readable messages.
- If an earlier version's interrupted ZIP import is followed by a changed ZIP, rerun once with `--no-resume`.
- When the database refuses to link a Beeper reply to its original message, the next sync that reads the chat tries again. Sources names the failed reply and its chat.
- Archive feed items that have a link but no title or text. Run `msgvault source feeds sync --full` to recover skipped items still listed in their feeds.
- Teams syncs now report only newly added messages in their counts.
- After you change `rooms` or `exclude_rooms` for Matrix, the next sync archives the available history that newly included rooms are missing, including messages sent while a room was excluded. Restart a running daemon for scheduled syncs to use the changed lists. To recover gaps left by an older version, run `sync-matrix --full` once.
- Stop idle syncs from accumulating copies of old sync state in the archive.
- The people sweep now keeps its claim on a person for as long as it works on
  them. On a large archive, gathering one person's evidence could outlast
  `lease_duration`, and the same scheduled run then claimed that person again
  and repeated the work up to `work_batch_size` times without making a
  request. If a person's claim is lost anyway, the run stops and the next run
  retries that person.
- Removing an account, running `gc`, purging a channel, or deleting dedup-hidden
  messages now also erases the text that people fact evidence quoted from those
  messages. Upgrading erases text left behind by earlier removals. The Web UI
  shows such evidence as "Excerpt unavailable".
- Matrix sync continues with other rooms when a room refuses access. Sources shows the run as Partial, and `sync-matrix` reports each refused room and its server reason before exiting with a non-zero status. The next sync retries the room and retrieves missed messages when access returns, even if the room is quiet.
- The Go client (`pkg/client`) no longer drops hybrid search results that include a chat message. A hit with an empty subject, snippet, or sender made the client read the response as an empty full-text result.
- Google Calendar events now store timestamps in UTC, and `build-cache` normalizes offset-bearing SQLite event timestamps to UTC. Existing archives rebuild their analytics cache once on upgrade so cached event times and UTC day buckets match SQLite without a resync.
- Person merges, splits, display-name updates, identity links, identity match reviews, and CardDAV participant-binding reconciliations no longer block other writes while the identity cache refreshes. If a refresh takes longer than two seconds, the request returns the committed result with `cache_state: "stale"` and finishes refreshing in the background.
- Scoped exact SQLite vector searches now filter candidate embeddings directly during vector lookup, avoid rescanning the full index, and reuse daemon message summaries for MCP semantic search.
- Semantic and similar-message searches over HTTP and MCP now return typed deadline and cancellation errors (`embedding_timeout`, `query_timeout`, `query_canceled`) with privacy-safe phase timings, retrieval mode, and cancellation origin. `GET /api/v1/search/similar` and `find_similar_messages` also report phase timings and retrieval mode on success.
- Fixed iMessage date filters for databases containing dates in both seconds and nanoseconds.
- Date filters now skip messages with no date.
- Discord sync continues with other channels when a channel returns HTTP 400 or 5xx, reports the failed channel, and retries it on the next sync.
- Plaud sync archives recordings again. Plaud began returning a recording's
  notes as an object holding the list, and every recording failed with
  "invalid notes inventory".
- Keep Messenger reactions and attachments on their original messages when a later export adds or omits messages.
- Importing the same conversation in different export formats, or a wider export into an archive from an older version, can create duplicate messages.
- Teams sync now saves messages read before a page fails and fetches the missing messages on the next sync.
- Beeper sources whose local message IDs were reassigned now pause instead of
  accumulating failed syncs or advising account removal. Run
  `msgvault sync-beeper reanchor --account <id>` to preview candidate anchors
  using stable provider identifiers and apply recovery with `--yes` without
  deleting archived history or changing source identity.
- iMessage imports now report unreadable message text in run errors and identify affected messages by chat and date when available.
- Teams sync names chats it could not read and explains how to recover.
- On Windows, saving a provider credential, server API key, or default CardDAV
  login now keeps an inheritable owner-only ACL on the token directory instead
  of stripping inherited access from existing Google OAuth `.json.lock` files.
  Re-saving a credential also restores access to lock files stripped by earlier
  releases.
- Mark missing Teams channel posts as deleted after an expired delta link triggers a complete reread.
- `msgvault embeddings optimize` now finishes building the semantic search accelerator while ongoing syncs append new message embeddings, restarting only if an already-copied vector is replaced or deleted.
- Renaming or clearing a person's display label keeps their matching saved profile name on CardDAV cards.
- `msgvault multimodal search` on SQLite now returns hits without failing to scan message timestamps.
- Keep saved iMessage imports searchable when an import is canceled.
- If msgvault can't save a Teams deletion, the next sync tries again. Sources
  shows which post failed and why. After an interrupted full sync, the next
  sync rereads unfinished chats and channels from the start, which can take
  longer on a large archive.
- A CardDAV card whose email or phone belongs to a person created from archived
  history is now attached to that person, instead of creating a second profile
  that has the name but no history. If the archived person has no name, they
  take the card's name and contact details. If the address belongs to several people,
  the card waits for [identity match review](usage/people.md#review-identity-matches).
  To find duplicates left by earlier syncs, run
  `msgvault carddav bind-participants --dry-run`, then merge them with
  `person merge`.
- Keep a Teams channel's saved place after a failed read so the next sync can retry it.
- An email whose plain-text part is blank now takes its body text from the HTML part, so newly archived messages are searchable and drafts and forwards quote their content.
- `import-emlx` now opens Apple's `Accounts4.sqlite` read-only. A wrong
  `--accounts-db` path is now an error; before, it created an empty database
  file at that path.
- `import-imessage` now verifies that `chat.db` matches the archived source and stops before writing if a rebuilt or different database reuses row IDs under different message GUIDs.
- `import-telegram --no-resume` now saves its progress, so the next run can
  resume an import that `--limit` or an interruption stopped.
- The Web UI conversation reader now has **Load earlier messages** and **Load later messages** buttons, so a long chat is no longer limited to the 51 messages around the one you opened. Each click adds up to 25 more messages without moving what you are reading, and the button goes away at that end of the conversation or of the selected time range.
- New Beeper syncs now archive each message of a merged chat once under its owning account's source, stopping duplicate copies from landing in the Beeper source and every member account's source. Messages from accounts skipped by `accounts` or `exclude_accounts` are no longer archived through other accounts in the same merged chat. Messages that omit `accountID` are still kept by each synced account that lists the container, and duplicate copies already written by earlier versions remain in the archive.
- `msgvault import-pst` lists the messages, attachments, and folders it left out, with reasons, and Sources shows them until a later complete import of the same PST brings them in.
- Show skipped Discord package rows in the source summary and import runs.
- Plaud sync now reads transcript segment start and end offsets in milliseconds
  instead of seconds, fixing inflated timestamps in archived transcripts.
  Recordings archived earlier are corrected automatically when a subsequent
  sync revisits them (pass `--full` if you also want to force-refresh unchanged
  projections).
- `msgvault multimodal build` and `resume` no longer stall when an attachment
  is archived first without its content and receives its bytes later, such as
  from a deferred media download.

## 0.26.0
<small>2026-11-19</small>

File messages to Tasks and Kata from the reader and the Files viewer, find an
email's related copies across accounts, and import LinkedIn and TikTok exports.
Facebook Page and Instagram inboxes archive as searchable chats, Bland calls
and emailed calendar invitations join your meetings, and one config can reach
several servers with `--remote <name>`.

[GitHub release](https://github.com/kenn-io/msgvault/releases/tag/v0.26.0) ·
[All changes since 0.25.0](https://github.com/kenn-io/msgvault/compare/v0.25.0...v0.26.0)

### Upgrade notes

- **The archive upgrades on first start.** Upgrading from 0.25.0 fills in the
  outcome of earlier fact decisions where their history shows it; decisions
  msgvault cannot settle show **Result unavailable** in Facts.
- **Review inferred CardDAV cards again.** msgvault holds back republication
  for people whose names, contact points, or postal addresses came from
  extraction, enrichment, or earlier MCP profile writes until you
  [review their cards](usage/people-carddav.md#review-inferred-changes-before-they-are-exported).
- **Upgrade servers before clients.** Running `export-messages` against a
  remote requires a 0.26.0 or newer server; an older server makes the CLI stop
  and ask you to upgrade it.
- **`[telemetry] enabled = false` is now ignored.** Usage reporting stays off
  unless you opt in or set `TELEMETRY_ENABLED=1`. To keep it off after opting
  in, set `MSGVAULT_TELEMETRY_ENABLED=0`; see
  [Usage reporting](configuration.md#usage-reporting). Consent changes take
  effect at the next start.

### New features

- File a message in Tasks or quote it in a Kata issue with
  [**Add to task…**](web-ui.md#read-messages) in the reader or the
  [Files viewer](web-ui.md#files-and-containing-context). Linked work appears
  under **Tasks** on each message. When you add a message to an existing task,
  **What's sent** shows the details that leave msgvault, including the full
  sent timestamp.
- Open [**Related copies**](web-ui.md#related-copies) beside an email to find
  archived copies, replies, and forwards across accounts and conversations.
  Each result shows its account and why it matches. Archive owners can also use
  `msgvault family show <id>`, the MCP `get_email_family` tool, or the
  [family read endpoint](api-server.md#get-apiv1messagesidfamily).
- Import a LinkedIn member data export with
  [`import-linkedin`](usage/linkedin.md): DMs, your posts, and your own
  comments. Import a TikTok **Download your data** export with
  [`import-tiktok`](usage/tiktok-export.md): DMs and the comments you wrote.
  Both accept a ZIP or an extracted folder and update existing entries when you
  import again.
- Archive a Page's Messenger inbox or a linked Instagram account's direct
  messages as searchable chats with
  [Facebook and Instagram messages](usage/meta-messages.md). Inbox polling
  imports the 20 most recent messages of each conversation.
- Capture new Meta activity as it arrives with the
  [Meta webhook receiver](usage/meta-webhooks.md): inbox messages, Facebook
  Page comment changes and mentions, and Instagram comments, live comments, and
  mentions. Polling sync stays available for backfill.
- Archive media in which other accounts tag a linked Instagram professional
  account with
  [Instagram mentions sync](usage/instagram-comments.md#archive-media-that-tags-the-account),
  and archive comments on the account's
  [ads](usage/instagram-comments.md#include-ad-media).
- [Hide, unhide, or delete](usage/facebook-comments.md#hide-or-delete-comments)
  an archived Facebook Page or Instagram comment with `msgvault comment moderate`,
  or [reply publicly](usage/facebook-comments.md#reply-to-comments) with
  `msgvault comment reply`. Each profile opts in with `actions`; delete needs
  `--yes`, and msgvault refuses to send the same reply to a comment twice.
- Archive [Bland calls](usage/meetings.md#bland) with `add-bland` and
  `sync-bland`. msgvault saves summaries, transcripts, and recordings locally,
  so they stay available after Bland's links expire.
- See emailed meeting invitations, updates, and cancellations in
  `calendar events`. Import `.ics` files with
  [`import-ics`](cli-reference.md#import-ics), and run
  `msgvault repair-derived` to extract invitations from email already in your
  archive. Only invitations sent by the meeting's organizer count.
- Open linked meeting notes and calendar events as one record, including a
  single occurrence of a recurring meeting, with `msgvault meetings links` or
  the MCP `get_meeting_record` tool. `meetings suggest` finds likely matches,
  `meetings link` and `meetings unlink` correct them, and your choices survive
  sync and rebuilds. See
  [Link calendar events and notes](usage/meetings.md#link-calendar-events-and-notes).
- Find Beeper voice memos by their spoken words in ordinary message search.
  Set `voice_transcript_search = true` under `[integrations.docbank]` and
  restart the daemon; see
  [Send audio to Docbank](usage/beeper.md#send-audio-to-docbank).
- Search recording transcripts by meaning with
  [`media search --mode semantic`](usage/searching.md#search-spoken-words), or
  combine meaning and keywords with `--mode hybrid`. This needs a Docbank server
  with semantic transcript search and `recording_search_profile` set under
  `[integrations.docbank]`.
- [Save someone you have never messaged](usage/people.md#create-a-person) with
  `msgvault person create`, then add contact details, employment, an address,
  and a note. `--publish` requests CardDAV publication. Creation refuses an
  email or phone msgvault already knows and names the match.
- Find people due for a check-in with
  [contact lists](usage/people.md#keep-in-touch-with-contact-lists). Assign a
  21-, 60-, 180-, or 365-day list or a custom interval, then run
  `msgvault person directory --cadence due` or sort by `most_overdue`. The same
  filters work over the API and MCP.
- Choose a server per command with `--remote <name>`, defining each archive
  under [`[remotes.<name>]`](configuration.md#remotesname) in one config.
  `[remote]` stays the default. A remote can get short-lived bearers from a
  local [credential helper](configuration.md#credential-helper) for read
  commands limited to approved sources.
- Run [`export-messages`](cli-reference.md#export-messages) against a remote,
  including with a
  [read-only client key](guides/remote-deployment.md#read-only-remote-clients).
  The server streams the same JSONL as a local export, and the CLI exits with
  an error if the stream ends before its completion record.
- Apps that embed msgvault's archive server and limit callers with
  `archive.WithSourceScope` can serve the CLI read commands to those callers,
  each covering only its authorized sources. See
  [Restrict reads to authorized sources](guides/embedding.md#restrict-reads-to-authorized-sources).
- Filter the owner [message change feed](api-server.md#get-apiv1messageschanges)
  by person, source, conversation, or incoming direction, over HTTP or with the
  MCP `list_changes` tool. A filtered page can be empty while more changes
  remain, so keep paging while `has_more` is true.
- Start and follow a bounded Gmail or IMAP historical import over MCP with
  `create_import_job`. Owners set a message limit and can narrow the import by
  date or Gmail query. Starting a job requires `--allow-import-writes` and
  confirmation.
- Read structured person profiles, their history, and stored photos over MCP
  with `get_person_record` and related tools. With `--allow-curated-writes` and
  explicit confirmation, an assistant can apply profile patches; the client is
  responsible for obtaining your approval.
- Find the right command by describing a task with
  [`msgvault cli search`](cli-reference.md#cli-search), for example
  `msgvault cli search "find email by sender"`. MCP clients can read the
  quickstart and every bundled [agent skill](guides/agent-skills.md#skills-and-the-mcp-server)
  through `msgvault.skills`.
- See which Gmail downloads, processing steps, and file saves sync still
  retries with
  [`msgvault diagnose-acquisition --source-id N`](cli-reference.md#diagnose-acquisition).
  `--all` adds failures that were resolved, retired, or could not be
  classified. An empty list does not prove the archive is complete.

### Improvements

- Search [Files](web-ui.md#files-and-containing-context) by filename beside the
  file type filters. The viewer shows the source message's title, date, and
  participants.
- [Facts](web-ui.md#saved-profiles-and-possible-duplicates) shows each field's
  saved value above its competing claims, where each claim came from, and why
  msgvault kept or changed the value. `person get --json` reports
  [when and how a saved person first appeared](usage/people.md#see-a-persons-first-archived-appearance).
- People and Relationships count each attended meeting once, even when linked
  notes and transcripts come from different sources or only one copy matches a
  filter. Meeting counts include occurrences with a transcript.
- Incomplete lists of unresolved follow-ups keep scanning history in the
  background, so later requests return more of them.
- An interrupted `sync-full` prints a command that resumes it with the same
  account, filters, configuration, and logging flags. It exits with status 130;
  on Windows, run the command in PowerShell 7.3 or later.
- MCP `get_message` segments recognize Thunderbird reply headers and quoted or
  forwarded history in Spanish, Italian, and Portuguese plain-text mail.
  `segments_version` is now `seg-v2`; refresh any cached `seg-v1` ranges.
- Email imports and repairs index explicit header links for related-copy
  lookups. Existing emails are indexed on their next sync or with
  `msgvault repair-derived`.

### Bug fixes

- A message you restore from Trash in Gmail or IMAP returns to search after
  the next sync confirms the restore. If a Gmail message you restored earlier
  is still hidden, run `msgvault sync-full you@example.com`.
- An unfiltered Gmail `sync-full` keeps label changes and deletions waiting in
  Gmail's history, so the next incremental sync applies them.
- `msgvault message-tags` reads a source-deleted message's current tags when
  the provider still has the message. Editing its tags is still refused.
- An IMAP sync no longer crashes when the server drops the connection and
  reconnecting fails, as DavMail does when it restarts. msgvault skips the
  mailbox or ends the run with an error.
- Circleback syncs wait and retry for up to about two minutes when Circleback
  answers `429 Too Many Requests`, instead of failing every remaining meeting.
- Scheduled Beeper imports stop between members of a large group chat when
  their time runs out, so other sources get a turn. Imported messages are kept
  and later runs finish the roster.
- Explore shows which sources are waiting for account matching and lets you
  retry each one. When an identity change saves but its cache refresh fails,
  **Retry** in People refreshes the related views without repeating the change.
- Clicking a Messages row near the bottom of a person page opens it without
  scrolling the row out from under the pointer.
- Scheduled person enrichment defers work to the next budget day when a
  request or cost budget runs out around midnight UTC.
- MCP operation tools report `operation_receipt_unavailable` when they cannot
  confirm a write's outcome, replacing `operation_response_limit_exceeded`,
  `operation_response_failed`, and `invalid_operation_response`. Read current
  state before retrying.

### Acknowledgements

Thanks to everyone who contributed to this release:

- [@AndrewWiggins](https://github.com/AndrewWiggins) for `msgvault diagnose-acquisition`.
- [@cpcloud](https://github.com/cpcloud) for opening Messages rows at the bottom of a person page, deferring enrichment at the budget boundary, and making the test suite and package installs more reliable.
- [@franklintra](https://github.com/franklintra) for clean IMAP failures when the connection is gone.
- [@mariusvniekerk](https://github.com/mariusvniekerk) for Facebook and Instagram inboxes, Meta webhooks, comment moderation and replies, Bland calls, a quieter Explore account catalog, and the release notes and telemetry documentation.
- [@rodboev](https://github.com/rodboev) for filing messages to Tasks and Kata from the reader and Files viewer, linked meeting records, suggestions, links, and splits, counting each meeting once, Facts sources and outcomes, first archived appearances, background follow-up scans, resuming `sync-full`, restoring Trash messages to search, account matching and identity refresh retries, uncertain MCP receipts, and opt-in usage reporting.
- [@salmonumbrella](https://github.com/salmonumbrella) for LinkedIn and TikTok imports, calendar invitations and `import-ics`, contact-list cadence, `person create`, semantic recording search, voice memo search, change feed filters, MCP historical imports, person records, and bundled guides, `msgvault cli search`, Thunderbird markers in three more languages, fairer Beeper scheduling, and property tests with rapid.
- [@sweenzor](https://github.com/sweenzor) for retrying Circleback rate limits.
- [@turian](https://github.com/turian) for keeping pending Gmail history through full backfills and reading tags of source-deleted messages.
- [@wesm](https://github.com/wesm) for named remotes, credential helpers, source-scoped CLI reads, remote `export-messages`, related email copies, and a faster person calendar.

---

## 0.25.0
<small>2026-11-14</small>

Connect Claude Code and Codex to your archive with one command, sync Microsoft
365 mailboxes from several organizations, and let assistants find the right
tool for a task, export one person's messages, and review staged deletions.
This release also replaces 0.24.0, which was withdrawn because its Linux
binaries did not start on most distributions.

[GitHub release](https://github.com/kenn-io/msgvault/releases/tag/v0.25.0) ·
[All changes since 0.24.0](https://github.com/kenn-io/msgvault/compare/v0.24.0...v0.25.0)

### Upgrade notes

- **0.25.0 includes everything in 0.24.0.** If you are upgrading from 0.23.0,
  follow the [0.24.0 upgrade notes](#0240) first. They cover document search
  moving to Docbank and upgrading clients together with the daemon.
- **On Linux, reinstall if 0.24.0 left msgvault unable to start.** The 0.24.0
  Linux binaries required glibc 2.43, so they failed with
  ``version `GLIBC_2.43' not found`` on Ubuntu 24.04, Debian 12, and other
  releases older than Ubuntu 26.04. `msgvault update` from 0.23.0 installed
  them anyway, which left a binary that could not run or update itself.
  Reinstall with `curl -fsSL https://msgvault.io/install.sh | bash`. The
  archive was not changed, because 0.24.0 exited before it opened anything.

### New features

- Connect Claude Code and Codex to your archive with
  [`msgvault agent setup`](cli-reference.md#agent-setup). The command installs
  skills and configures MCP access, the connection assistants use to work with
  msgvault. [`msgvault setup status`](cli-reference.md#setup-status) reports
  each installed agent's connection status and any repair command.
- Sync Microsoft 365 mailboxes from
  [multiple organizations](guides/oauth-setup.md#mailboxes-in-multiple-organizations)
  without switching configuration between runs. Define named apps under
  `[microsoft.apps.NAME]` and select one with
  `msgvault add-o365 ADDRESS --oauth-app NAME`. Teams, contacts, and the web
  add-source form continue to use `[microsoft]`.
- Find MCP tools by describing a task with
  [`search_tools`](usage/chat.md#find-tools-for-a-task). Search runs locally
  and returns relevant tools with their descriptions and inputs, limited to
  those available to the connection.
- Export one person's messages as JSONL through an MCP-connected assistant
  with [`export_person_messages`](usage/chat.md#available-tools). Archive
  owners receive the export, manifest, and completion receipt without running
  `msgvault export-messages` separately. Exports must fit within the 512 KiB
  response limit.
- [Review staged deletions through MCP](usage/chat.md#staged-deletion-via-mcp)
  without enabling writes. Archive owners can list deletion batches with
  `list_deletions` and read a batch's receipt with `get_deletion`. These tools
  are unavailable to delegated sessions.

### Improvements

- Remove leftover Microsoft tokens when removing a Graph mail or IMAP source.
  msgvault attempts cleanup across the default and named apps, keeps tokens
  another active source still uses, and warns when unreadable IMAP settings
  prevent cleanup.
- Identify an IMAP account's authentication method through the optional
  `auth_method` field on `GET /api/v1/cli/accounts`, when its settings are
  readable. See [API compatibility](api-server.md#api-compatibility).

### Bug fixes

- Run the Linux release binaries on distributions back to Ubuntu 22.04 again.
- Keep your working installation when an update cannot run.
  [`msgvault update`](cli-reference.md#update) checks that the new binary
  starts before replacing the installed one. A failed, timed-out, or canceled
  check leaves the existing binary in place and reports why.
- Restore provider credentials, CardDAV logins, and the server API key on
  Windows with the required access permissions. Restore preserves files
  omitted from the backup and reports permission conflicts. To repair a
  conflict, move the conflicting file aside, stop the daemon, and rerun
  [`msgvault backup restore`](cli-reference.md#backup-restore)
  `SNAPSHOT --repo REPO --target DIR --permissions-only`.

### Acknowledgements

Thanks to everyone who contributed to this release:

- [@AndrewWiggins](https://github.com/AndrewWiggins) for documenting how full-text indexing works and simplifying how sync records partial imports.
- [@rodboev](https://github.com/rodboev) for `msgvault agent setup`, Microsoft 365 mailboxes in multiple organizations, Microsoft token cleanup when removing a source, and the IMAP authentication method in the accounts API.
- [@salmonumbrella](https://github.com/salmonumbrella) for task-based tool search, JSONL export of one person's messages, staged deletion review through MCP, and Windows credential restores.
- [@wesm](https://github.com/wesm) for keeping the installed binary when an update cannot run.

---

## 0.24.0
<small>2026-11-13</small>

Bring in RSS feeds, X and Discord message archives, Facebook Page and Instagram
comments, and any custom source through a single import endpoint. See which
questions are still waiting on a reply. Assistants get safer drafting: warnings
for sensitive content and unfamiliar recipients, and sign-in codes withheld
from delegated reads. Turn on search by meaning from Settings, search attached
documents through Docbank, and use the Web UI comfortably on a phone.

Withdrawn: its Linux binaries did not start on most distributions. Install
[0.25.0](#0250), which includes these changes.

[All changes since 0.23.0](https://github.com/kenn-io/msgvault/compare/v0.23.0...v0.24.0)

### Upgrade notes

- **Document search moved to Docbank.** msgvault no longer extracts document
  text itself. `msgvault documents`, `/api/v1/documents/*`, and MCP
  `search_document_attachments` are gone, and the upgrade drops the local
  document text tables. Set `document_profile` under `[integrations.docbank]`,
  grant consent in Docbank, then search with `msgvault media search`. Backups
  made before the upgrade keep the old tables and still restore. See
  [Search document text through Docbank](configuration.md#search-document-text-through-docbank).
- Remove `[attachments.documents]` and drop `document_text` from
  `allowed_sources`. The loader warns and ignores both. A people inference
  provider that listed `document_text` needs a fresh
  `msgvault person provider check <name>` and
  `msgvault person provider consent <name> --yes` before inference resumes.
- Use `media search --person <id> --direction from_person` in place of
  `person files --lane documents`. The replacement has no date filters or
  cursor. Mistral processing needs Docbank 0.17.0 or later, and Docbank
  reprocesses mirrored files, so Mistral users pay for OCR again.
- Upgrade the CLI and other clients together with the daemon. File-list and
  suggestion responses now return `content_available: null` for files that
  haven't been checked. Apps that embed msgvault's archive reader need this
  release too.

### New features

- Follow RSS, Atom, and JSON [feeds](usage/feeds.md) with
  `msgvault source feeds`. Import subscriptions with `--opml`, schedule
  updates, and keep archived items after publishers remove them.
- Archive [Facebook Page comments](usage/facebook-comments.md) and comments on
  linked professional [Instagram accounts](usage/instagram-comments.md),
  including nested replies. Unfinished syncs resume on the next run.
- Import direct and group messages from extracted X archives with
  [`msgvault import-x`](usage/text-messages.md#import-x), including local DM
  media. Newer encrypted chats are not supported.
- Import your own sent Discord messages, including DMs, with
  [`msgvault import-discord-package`](usage/discord.md#import-a-personal-data-package).
  These packages don't contain incoming messages or attachment files. Support
  for the current JSON package format is experimental.
- Keep [Matrix](usage/matrix.md#media-behavior-and-limits) photos, stickers,
  audio, video, and files, including encrypted attachments. Sync also finds
  media in messages archived earlier. By default it skips rooms over 20
  members and files over 250 MiB.
- Schedule WhatsApp for Mac and iMessage imports in the daemon. Configure
  [`[[whatsapp_apple]]`](configuration.md#apple-whatsapp-sources) and
  [`[imessage]`](configuration.md#imessage), then use Sources to check runs or
  sync now.
- [Turn on search by meaning](usage/vector-search.md#turn-on-search-by-meaning)
  from web Settings without restarting. Setup reuses a compatible Ollama or
  downloads the built-in server, then builds the index.
- See [open loops](usage/open-loops.md): questions waiting on a reply from you
  or from someone else. `msgvault loops` lists, completes, snoozes, and
  reopens them. People Details shows a read-only list, and MCP assistants can
  record decisions you approve.
- Import messages from custom sources with
  [`POST /api/v1/import/message`](usage/message-import.md). Sending the same
  message again updates it instead of adding a copy, and it is
  keyword-searchable as soon as the request returns.
- Search mirrored documents and images by meaning with `msgvault media search`
  and MCP `search_media`. Set `attachment_search_profile` under
  `[integrations.docbank]` to a profile whose files Docbank has already
  embedded. See [attachment search](usage/searching.md#search-mirrored-attachment-text).
- See [sensitive-content warnings](usage/chat.md#draft-tools) in MCP draft
  receipts, including findings in quoted history. Run
  `msgvault mcp --confirm-sensitive-drafts` to require your approval before a
  flagged draft reaches the provider. The client must support confirmation
  prompts.
- Check email draft recipients against [past contact in the archive](usage/chat.md#recipient-evidence-on-new-drafts).
  MCP and JSON results flag unfamiliar addresses. The check is advisory and
  does not authorize sending.
- Keep sign-in codes, password-reset links, and magic links out of delegated
  reads unless the token includes `verification.read`. Detection is
  heuristic, and search-based confirmation is not covered. See
  [verification content](api-server.md#verification-content).
- Read [sender-authentication results](configuration.md#sender-authentication)
  on individual emails after you name trusted receivers for a source. JSON and
  MCP report whether a trusted receiver confirmed the From domain you see.
- Tell newly written text apart from quoted history, forwards, and signatures
  in MCP message reads with `include_segments: true`.
- Look up partial street addresses with
  [`msgvault address autocomplete`](cli-reference.md#address) and fetch a
  chosen suggestion with `msgvault address select`. This needs
  `MSGVAULT_GOOGLE_PLACES_API_KEY`, uses separately billed Google Places
  services, and doesn't change the archive.
- Mark older email attachments as inline or standalone with
  [`msgvault repair-attachment-roles`](cli-reference.md#repair-attachment-roles),
  without turning on document indexing.
- Track feedback decisions and follow-through with the
  [`msgvault-feedback` skill](guides/agent-skills.md#follow-through-on-feedback),
  installed by `msgvault skills install`. Accepting feedback, making the
  change, and reporting back stay separate steps.

### Improvements

- Preview CSV, TSV, text, and audio in [Files](web-ui.md#files-and-containing-context).
  See the message a file came from, step through results, and use PDF page
  counts and zoom. Missing archived content gets an explanation instead of a
  download button.
- Browse Messages, Files, and grouped results on a phone without scrolling
  sideways. Toolbars fit on one row, messages open in a full-width reader, and
  Back returns to the row you opened.
- Inspect grouped messages with counts, sizes, activity, and frequent
  participants. Month and Year groups list newest first in your time zone.
- Curate people with readable merge history and split choices based on
  addresses. When someone else saved a job edit first, see the saved record
  and choose between your edits and the saved version.
- Find built-in and custom people fields together in Settings. Person tasks
  show their lists and use one add field with a searchable list picker.
- File a message to a new or existing task or Kata issue from one dialog.
  Existing destinations load right away, and new task descriptions link back
  to the message.
- Find commands through a reorganized command palette with recent commands
  and archive search as a fallback. Keyboard help shows every shortcut at once
  on wide screens.
- Find messages by sender name, address, or phone number with `from:` in the
  CLI, MCP, and web search. Full addresses match exactly and domains match by
  suffix. Repeated `from:` values must all match, including in CLI searches
  that used to match any of them.
- Searches and sender, domain, and label lists say when more results exist
  past the limit, with a hint for fetching more.
- See GitHub notification email, including bot notifications, under the
  GitHub author in People. The original From address is kept. Configure other
  [relay senders](configuration.md#relayed-email-senders).
- Read Messages while SQLite auto mode rebuilds its analytics cache. Exports,
  folder listings, and policy reads also run alongside imports and syncs.
- Search and browse large archives faster. SQLite keyword search, JSON
  snippets, selective address and label filters, large-chat paging, and
  People search load less unrelated data.
- Finish daemon imports, syncs, and message repairs without waiting for
  attachment packing. Packing runs as scheduled work, up to six hours later.
  Loose files stay readable, and packing errors appear in job status.
- Keep [daemons you start explicitly](cli-reference.md#daemon) running until
  you stop them. Automatically started daemons still stop when idle, and
  status says which applies. `msgvault serve` prints the running daemon's web
  URL when one already owns the archive.
- [Install](setup.md) puts `msgvault` on your PATH in new Bash, Zsh, and Fish
  terminals. Set `MSGVAULT_NO_MODIFY_PATH=1` to leave shell profiles alone.
- Stop more queries, requests, and helper processes with Ctrl-C or daemon
  shutdown. Work that must follow a committed write, such as a cache refresh,
  still finishes.
- Connect Docbank and Kata over plain HTTP on a trusted private network with
  `trust_private_network = true`. API keys travel unencrypted when this is on.
- See account lists sooner when fresh counts are slow. Older counts show
  their age, and JSON marks them stale.
- [MCP](usage/chat.md#tools-available-for-your-archive) loads only the tool
  families that match the archive's sources and integrations. Reconnect stdio
  clients after adding a source to see new tools.

### Bug fixes

- Keep Gmail archives complete after an interrupted full sync. Resuming keeps
  the original History position, so the next incremental sync collects mail
  that arrived during the pause. A full sync interrupted under an older
  release rescans once without downloading archived messages again.
- Retry failed Gmail label changes and deletions instead of skipping them.
  Recovering from an expired History cursor also refreshes labels on messages
  already in the archive.
- Restore missing Gmail attachments and remote images after a failed or
  interrupted save, using the retained original instead of fetching the
  message again. For older messages without a retry record, run
  `repair-derived --attachment-message <message-id> --source-id <source-id>`.
- Keep [IMAP](usage/imap.md) flags current on servers without CONDSTORE,
  including Proton Mail Bridge and DavMail. Incremental sync refreshes the
  newest 5,000 archived messages in each mailbox. Run `sync-full --noresume`
  to refresh older ones.
- Sync IMAP folders with non-ASCII names without rescanning the whole account
  on servers that advertise both IMAP4rev1 and IMAP4rev2.
- Finish scheduled Inline and Beeper passes on busy daemons instead of
  restarting work already done. Beeper also skips unchanged recent messages
  and reports new messages separately from updates.
- Recover from Plaud rate limits with longer waits and a slower request rate.
  Set `limit` in [`[[plaud]]`](configuration.md#plaud-sources) to check a large
  library over several scheduled runs.
- Keep the full text of long iMessage messages, including non-Latin text and
  emoji. Rerun [`import-imessage`](usage/text-messages.md#import-imessage) to
  repair messages still in `chat.db`.
- Archive Slack files served through signed redirects instead of retrying
  downloads that always fail.
- Connect [iCloud Contacts](usage/people-carddav.md#icloud-contacts) with
  `add-carddav --icloud <apple-id>` and an Apple app-specific password. If
  Apple moves the account to another server, sync asks you to reconnect.
- Find email addresses, host names, version numbers, and phone numbers in
  PostgreSQL searches. Older entries are reindexed in the background after the
  upgrade, so results stay incomplete until that finishes.
- Keep existing message text when repair finds an empty stored original.
  Interrupted automatic repairs resume where they stopped, and
  `repair-message --audit` reports comparisons it couldn't settle.
- Export each message once, without duplicates at page boundaries. Large
  exports also finish faster.
- Keep message lists filled while scrolling person and domain pages. Direct
  message links open inside the normal app with the message selected.
- Warn before leaving Settings or reloading would discard edits in forms that
  save on their own. Restart notices name the machine and the commands to
  run, and terminal settings scroll on short screens.
- Keep encrypted Matrix edits attached to their original message when an
  older edit is recovered.
- Leave inactive members out of new WhatsApp for Mac group imports. Members
  imported earlier stay as they are.
- Expand recurring calendar events correctly across the end of a leap year,
  and keep Google meeting rooms out of People unless linked to a real person.
- Keep Unicode intact in streamed daemon output and shortened CLI text. Windows
  daemon helpers no longer flash console windows.
- Record employment from people sweeps again when the model names the
  organization as plain text or writes dates such as `2023-05`.
- Keep activity calculations moving across identity changes, without
  restarting the scan or queuing endless follow-up work.

### Acknowledgements

Thanks to everyone who contributed to this release:

- [@AndrewWiggins](https://github.com/AndrewWiggins) for keeping Gmail labels and deletions in sync, restoring missing Gmail attachments from retained originals, protecting message text during repairs, and documenting Gmail durability.
- [@cpcloud](https://github.com/cpcloud) for cancelling database, HTTP, and helper work with the caller, the Conventional Commits policy, and faster CI.
- [@eserie](https://github.com/eserie) for archiving Matrix media and reporting Apple imports that can't open their database.
- [@franklintra](https://github.com/franklintra) for IMAP flag refresh without CONDSTORE, Slack signed-redirect downloads, `repair-attachment-roles`, people-sweep employment records, and active-only WhatsApp group members.
- [@jasonkuhrt](https://github.com/jasonkuhrt) for RSS, Atom, and JSON feeds and the custom-source message import endpoint.
- [@maciej](https://github.com/maciej) for non-ASCII IMAP folder names.
- [@mariusvniekerk](https://github.com/mariusvniekerk) for resuming Gmail full syncs at the right History position, Plaud rate-limit recovery, finishing busy Inline and Beeper passes, and leaner CI.
- [@nzoschke](https://github.com/nzoschke) for labels in DuckDB message lists and local source credential helpers.
- [@pavelzak](https://github.com/pavelzak) for recovering CSV attachments behind a stray delimiter.
- [@rodboev](https://github.com/rodboev) for the phone-friendly Web UI, Files previews, grouped messages, the command palette, scheduled Apple imports, search by meaning from Settings, sensitive-draft warnings, sender authentication, withholding verification content, message segments, Docbank document processing, and many speed improvements across search and browsing.
- [@salmonumbrella](https://github.com/salmonumbrella) for Facebook Page and Instagram comments, X and Discord imports, attachment search by meaning, recipient checks on drafts, address lookup, iCloud Contacts, the feedback skill, deferred attachment packing, and trusted private-network connections.
- [@wesm](https://github.com/wesm) for open loops, full text for long iMessage imports, archived link indexing, and unsaved-edit warnings in Settings.

---

## 0.23.0
<small>2026-11-04</small>

Find your way through a redesigned Web UI built around Messages, People, Files,
and Sources. Bring Telegram, Inline, and Pocket into your archive, recover
encrypted Matrix history, and connect AI assistants straight to the daemon.
Large archives open, search, and refresh faster.

[GitHub release](https://github.com/kenn-io/msgvault/releases/tag/v0.23.0) ·
[All changes since 0.22.0](https://github.com/kenn-io/msgvault/compare/v0.22.0...v0.23.0)

### New features

- Import Telegram Desktop JSON exports with
  [`msgvault import-telegram <export-dir>`](usage/text-messages.md#import-telegram).
  Re-imports add new messages and missing media while preserving previously
  archived text. Single-chat exports require `--me`.
- Archive [Inline](usage/inline.md) chats and threads with scheduled, resumable
  sync and attachment capture. Browser OAuth is the default connection; an
  authenticated Inline CLI connection is also available.
- Add personal [Pocket](usage/meetings.md#pocket) meeting sources with
  `add-pocket` and `sync-pocket` to archive transcripts and recorded actions.
  Audio downloads and organization API keys are not included.
- Recover encrypted [Matrix](usage/matrix.md) history from your account's
  server-side key backup, including edits, reactions, and replies. Setup
  requires a recovery secret, or `--skip-key-backup` to retain placeholders.
  Keys absent from the backup remain unavailable.
- Keep locally available iMessage photos, videos, and voice notes with
  [`import-imessage`](usage/text-messages.md#import-imessage). Configure
  `[imessage].media_max_participants` and `max_media_mb`, or pass
  `--max-media-mb` for one import. Defaults remain 20 participants and 250 MiB
  per file.
- List archived calendar events with
  [`msgvault calendar events --from <date> --to <date>`](usage/calendar.md#list-archived-events).
  Results expand repeats, show moved meetings at their new times, and mark
  cancellations. Existing Google Calendar archives need no re-sync.
- Browse [people and domains](web-ui.md#people-and-domains) in one People
  workspace, with messages, files, calendars, and editable profile details
  together. Saved profiles remain available even without archived messages.
- Review possible duplicates through **People → Filter → Possible duplicates**.
  Merge profiles, keep them separate, undo a decision, or split a merged profile
  through History. See [saved profiles and possible duplicates](web-ui.md#saved-profiles-and-possible-duplicates).
- Preview contact tiers with `person tiers preview` and inspect the reasons with
  `person tiers explain <person-id>`. Tiers reflect message exchanges, shared
  meetings, and qualifying answered calls. Previewing does not track anyone.
  See [choose people to maintain](usage/people-automation.md#choose-people-to-maintain).
- Track or untrack several people in one command by passing multiple IDs to
  `person track` or `person untrack`.
- Find archived chats across networks with [`find-chat`](cli-reference.md#find-chat)
  and MCP `find_chat`. Results include network labels and a message reference
  for opening the chat.
- Search text inside mirrored PDFs and documents through
  [media search](usage/searching.md#search-mirrored-attachment-text), the HTTP
  API, and MCP. Attachment results open their messages and require attachment
  mirroring.
- Enable [local semantic search](usage/vector-search.md#enable) without setting
  up an embedding server. Switching from Ollama's `nomic-embed-text` preserves
  the existing index; switching from another model asks before rebuilding it.
- Connect an authenticated Streamable HTTP MCP client directly to
  `msgvault serve` at [`/mcp`](usage/chat.md#native-daemon-endpoints). Reads
  require the owner bearer key. `--mcp-allow-writes` enables a separate
  `/mcp/writes` catalog, with additional write families requiring their own flags.
- Read the MCP connection and safety guide offline with
  [`msgvault quickstart --mcp`](cli-reference.md#quickstart), without a
  configured archive or running daemon.
- Read archive totals with [`msgvault stats --json`](cli-reference.md#stats),
  including active and source-deleted message counts and the scope they cover.
- Find saved people with `person directory --query` or literal,
  case-insensitive `--address` filtering. Address filtering is also available
  through the Directory API and MCP. See [People](usage/people.md).
- Inspect and save room policy overrides with
  [`msgvault policy list`, `set`, and `reset`](cli-reference.md#policy). This
  release does not enforce those tiers or hide rooms.

### Improvements

- Navigate the Web UI through Messages, People, Files, and Sources. Saved
  searches live in the sidebar, and the footer status dot opens queued jobs,
  running jobs, failures, and past runs. See the [Web UI guide](web-ui.md).
- Save ordinary settings through one **Save changes** bar. Settings opens on
  Overview, warns before leaving with unsaved edits, and identifies changes
  that require a restart.
- Find attachments, recordings, linked tasks, and actions under each message.
  Message menus offer original downloads, meeting export, text or HTML
  switching, and **Add to task** where available.
- Manage mail and Contacts sync independently in Sources. Staged deletion
  batches show their date, message count, and account, and staging opens a
  review dialog before `msgvault delete-staged` performs deletion.
- Load message lists, searches, statistics, person files, and large conversation
  windows faster. In a SQLite benchmark, opening a message in a million-message
  conversation drops from about two seconds to 98 ms.
- Refresh analytics faster after sync on Linux, macOS, and Windows. Measured
  incremental updates after one added message take 23% less time on Linux and
  29% less on macOS and Windows.
- Build analytics with a memory budget based on available resources unless
  explicitly configured. Large chat archives and linked participant sets use
  less memory, and exhaustion errors identify the limits and retry command.
- Import SQLite mailboxes and growing group chats faster. Participant merges,
  attachment verification, and message deletion or re-embedding also avoid
  repeated work across unrelated archive data.
- Select verification samples faster with `msgvault verify`. Selecting 1,000
  samples from a million-message SQLite archive takes about 233 ms instead of
  95 seconds in benchmarks.
- Let queued mail and contact syncs run during large indexing jobs. Automatic
  indexing yields in bounded passes, and `embeddings optimize` allows archive
  writes between preparation batches.
- Choose activity day boundaries during `msgvault setup`. Restart the daemon
  after changing the time zone; later activity updates re-date existing rows.
- See which Beeper chats failed and which command retries their messages or
  media. Slack sync and media backfill summaries also include an example
  download error.

### Bug fixes

- Keep previously indexed messages searchable across daemon restarts while
  keyword backfill fills remaining gaps.
- Find newly imported or edited iMessage, SMS, and Google Voice messages by
  keyword immediately. Re-run imports or the normal search backfill to fill
  existing omissions.
- Remove archived iMessage text when a re-import finds that the source body is
  empty, including after an unsend. The message record remains in the archive.
- Include Spam and Trash in Gmail full sync. To recover historical omissions,
  run one unfiltered, unlimited `sync-full` without query, date, or limit filters.
- Retry failed Gmail downloads and saves during later incremental syncs, even
  without new mail. Sync stops before advancing its checkpoint if it cannot save
  the failure record. Older failures outside the retained retry history still
  require a full sync.
- Respect saved IMAP folder exclusions during scheduled and manual syncs.
  Configure [`sync.imap_skip_folders`](configuration.md#sync) by account;
  explicit folder flags replace those exclusions for one run. Filtered syncs
  pause deletion tracking.
- Wait and retry when an IMAP server rejects reads because of command limits.
  Set `[sync].imap_max_commands_per_minute` and restart the daemon to enable
  pacing. The default `0` leaves pacing off.
- Keep drafts and unsent messages out of relationship activity and person file
  listings while retaining them in general search. Re-import Synctech backups to
  correct older draft, queued, and failed text classifications.
- Load person calendars, timelines, and domain details without the previous
  memory exhaustion on large chat archives. The TUI relationship calendar also
  loads with default system time zones; Windows groups its days in UTC and
  labels that choice.
- Show readable text for HTML-only email in the TUI and `show-message` through
  the daemon. JSON output keeps HTML in `body_html` instead of mislabeling it as
  plain text.
- Flag messages whose HTML appears to hide readable text in MCP and CLI output.
  Detection checks inline styles and legacy attributes, so an unset flag does
  not guarantee that all text was visible.
- Stage every source-deletable match through MCP `stage_deletion`, up to
  100,000, or refuse without saving a batch. Larger queries receive guidance to
  narrow the search.
- Reconnect local MCP proxies after a daemon restart without restarting the proxy.
- Leave supervised daemons for systemd or launchd to restart after
  `msgvault update`. Use `--no-restart` to leave a self-started daemon stopped.
  Homebrew installations receive `brew upgrade msgvault` guidance instead of
  self-updating.
- Preserve the host daemon's runtime record when commands run inside a
  PID-namespace sandbox.
- Report empty stored originals as sample errors in `verify` and as
  inconclusive in Gmail audits. Verification sample errors appear in the summary
  without changing the exit status.
- Restore Mistral document extraction with `mistral-ocr-4-1`. Update or remove
  an explicit `mistral-ocr-4-0` setting, then run
  `msgvault documents probe-mistral` and `msgvault documents consent-mistral` again.
- Process long PDFs through Docling in 50-page jobs and reuse saved progress
  after restarts. Saved range text is plaintext; status and backups disclose it,
  and `documents purge-derived` removes it.
- Complete embedding builds when a message contains only invisible or control
  characters by skipping empty content.
- Reject schedules with out-of-range wrapped values in both Settings and the
  daemon. Rewrite previously saved invalid ranges, such as `60-5`, using valid
  field values.
- Apply HTML sanitizer bypass fixes to email rendering in the Web UI.

### Acknowledgements

Thanks to everyone who contributed to this release:

- [@AndrewWiggins](https://github.com/AndrewWiggins) for complete Gmail full syncs that include Spam and Trash, retrying failed Gmail downloads, and verifying empty stored originals.
- [@cpcloud](https://github.com/cpcloud) for faster person and domain pages, lower Explore memory use, consistent page headers, and CI hardening.
- [@elviskahoro](https://github.com/elviskahoro) for keeping sync progress lines aligned.
- [@eserie](https://github.com/eserie) for decrypting Matrix history from the account's key backup.
- [@franklintra](https://github.com/franklintra) for full-height saved view rows.
- [@hansn74](https://github.com/hansn74) for faster attachment verification and fixing empty embedding inputs.
- [@mariusvniekerk](https://github.com/mariusvniekerk) for running archive reads in parallel, restoring Mistral document extraction, Web UI security updates, and shared build caches.
- [@morajabi](https://github.com/morajabi) for the Inline source.
- [@rodboev](https://github.com/rodboev) for the redesigned Web UI, Telegram imports, attachment text search, shared local embeddings, saved IMAP folder exclusions, long Docling PDFs, and many speed and memory improvements.
- [@salmonumbrella](https://github.com/salmonumbrella) for Pocket meetings, native daemon MCP, archived calendar events, finding chats, the MCP quickstart, IMAP command-limit pacing, and analytics memory budgets.
- [@sweenzor](https://github.com/sweenzor) for listing the Beeper chats behind sync errors.
- [@wesm](https://github.com/wesm) for contact tiers, iMessage attachments, tracking several people at once, room policy overrides, and calendar event state in message details.

---

## 0.22.0
<small>2026-10-23</small>

Archive Matrix rooms, Plaud, Twenty, Omi, Chatwoot, and Twilio, search spoken
words in recordings, and control calendar events from the CLI, HTTP API, and
MCP. This release builds msgvault with Go 1.27.3, whose `crypto/x509` rejects
the compromised intermediate certificates listed in
[GO-2026-6809](https://pkg.go.dev/vuln/GO-2026-6809) for every TLS connection,
even before the operating system's trust store is updated.

[GitHub release](https://github.com/kenn-io/msgvault/releases/tag/v0.22.0) ·
[All changes since 0.21.0](https://github.com/kenn-io/msgvault/compare/v0.21.0...v0.22.0)

Known issue: `documents` commands that use Mistral fail in 0.22.0 because
Mistral retired the pinned `mistral-ocr-4-0` model. 0.23.0 fixes this.

### Before upgrading

- Cron schedules now use go-cron. Schedules with a step as large as its range, such as `*/60 * * * *`, and an empty zone name, such as `CRON_TZ= 0 3 * * *`, are rejected. Replace them first, for example with `0 * * * *` and `CRON_TZ=UTC 0 3 * * *`.
- A standalone ` | ` between full-text searches now means OR. Quote it as `"a | b"` to search for the literal text. Saved Views created before this release keep the literal meaning.
- Stored people provider keys move into `tokens/provider-credentials.json` the first time msgvault uses them. An older release cannot read that file, so before downgrading run `msgvault person provider remove <name>` for each profile with a stored key.
- A stored person-enrichment suppression key now overrides `suppression_key_env`. Make the two agree before upgrading.
- A server bound to a non-loopback address without an API key now generates `tokens/server-api-key` and reuses it, so the Web UI asks for a login on `127.0.0.1` too.
- msgvault now sends anonymous usage telemetry. Turn it off with `[telemetry] enabled = false`, `MSGVAULT_TELEMETRY_ENABLED=0` or `DO_NOT_TRACK=1`.

### New features

- Archive joined Matrix and Element rooms from any homeserver with `msgvault add-matrix --homeserver <url> --user-id <id>` and `sync-matrix`, on demand or on the `[matrix]` schedule. Edits show their newest text, and redacted edits and reactions are removed. Only plaintext rooms are supported.
- Archive Plaud cloud recordings, full transcripts with speaker labels, and every note tab as searchable meetings with `add-plaud` and `sync-plaud`. `--limit`, `--after`, `--full` and `--probe` bound, filter, repair or dry-run a sync. Audio stays at Plaud.
- Archive Twenty call recordings, including those from its Granola, Fathom, Fireflies and Teams integrations, as searchable meetings with `add-twenty` and `sync-twenty`.
- Archive Omi conversations with summaries, action items and speaker transcripts from hosted or self-hosted Omi. Sources share resumable sync and per-key request pacing.
- Archive Chatwoot shared inboxes, files, source transcripts and linked call meetings.
- Archive Twilio calls as searchable meetings, with their recordings saved locally up to 1 GiB each by default (`max_media_mb`).
- Keep Muesli M4A and WAV recordings as meeting attachments with `recordings = true`, including from a remote recorder's Mac. Sync Muesli to a remote daemon with the owner credentials in `[remote]`, and keep it current with `sync-muesli --watch` or Muesli's completion hook.
- Give Notion meeting attendees verified email addresses, guests included, by adding a workspace-users integration token as `users_token` on a `[[notion_meetings]]` entry, then rerunning `sync-notion-meetings`.
- Archive Slack with a token limited to public channels, including channels you haven't joined; `search:read` is no longer required. Turn private channels on or off with `[slack].private_channels` or `sync-slack --private-channels`.
- Search spoken words in recording transcripts with `msgvault media search`, MCP `search_media` and `GET /api/v1/media/search`. Everything search shows transcript matches for plain-word full-text queries, and the Web reader shows each recording's transcript under the expanded message.
- Route Loom and Cap links and native Teams recording pointers to Docbank for transcripts, with separate reference consent. Self-hosted Cap requires an exact configured origin.
- Mirror stored attachments to a Docbank folder, including files retained after source deletion. Status reports progress and failures, and message and attachment details show delivery receipts. Requires HTTP API schema 3.23.0.
- Extract document text on your own hardware with a self-hosted Docling Serve instance: set `provider = "docling"` and `endpoint` under `[attachments.documents]`.
- Match any of up to eight pipe-separated alternatives in full-text message search, for example `invoice | receipt`. Remote clients need a daemon with API schema 3.19.0 or newer.
- Find mail by the address that received it with `received:work@example.org`, and add sent mail and calendar events with `account:work@example.org`. The TUI account picker, the Web UI's Explore account filter, MCP and vector and hybrid search accept the same choices.
- Create, update, delete and move calendar events, respond to invitations and check availability from the CLI, HTTP API and MCP. Write consent and source permissions are opt-in, and guest notifications default to `none`.
- Read and edit Gmail labels, IMAP keywords and Microsoft Graph categories on an archived message with `msgvault message-tags`, HTTP or MCP. Microsoft Graph sync now archives categories, so the first sync of an existing Microsoft account walks every folder once.
- Quote an exact passage from a message, transcript or file in a Kata issue from the Web UI, `msgvault kata`, HTTP or MCP (`--allow-kata-writes`). `msgvault kata issues` finds issues that already cite a message or file, and `msgvault kata context` reads back each cited passage.
- Prepare and manage drafts through MCP with the caller's own daemon permissions, including restricted agent grants. msgvault never sends.
- List the email addresses, phone numbers and chat IDs your archive holds for a person with `msgvault person identities` or `GET /api/v1/people/{id}/identities`, to pick an address for `draft-compose --to`.
- Find people by name and read the messaging routes your archive has verified for a person through MCP `find_contact_candidates` and `get_person_messaging_routes`, or the matching `/api/v1/people/` routes.
- Let MCP clients check source status and scheduler work, request syncs, change Slack conversation selection and edit display names. Source writes need `--allow-source-writes`, display-name edits need `--allow-profile-writes`, and HTTP also needs `--http-allow-writes`.
- Sync Microsoft 365 and Outlook.com contacts over CardDAV with `msgvault add-carddav --microsoft <email>`.
- Look up a person by a subscribed CardDAV card's UID with `msgvault person get --vcard-uid <uid>`.
- Find a person's attachment when you misremember its name by one letter with `msgvault person files <person-id> --filename <name> --fuzzy-filename`.
- Link many people at once from Relationships: hover to show checkboxes, Shift-click for ranges or select all, then choose **Same person…**. Directory and Saved views add bulk deletion.
- Click a day on a relationship's activity heatmap to show that day's messages in the timeline.
- Merge a replaced or duplicate account into one live source with `msgvault merge-account --from <account> --into <account> --dry-run`, then again with `--yes`. `update-account` adds `--alias`, `--history-only` and `--accept-reanchor`.
- Grant read-only remote clients their own reader credentials with response limits and optional collection writes.
- Issue agent tokens for scoped archive reads through the remote CLI and MCP with `msgvault agent-token issue`, optionally with `--expires`. Requires `[server] agent_access = true`.
- Keep Google OAuth client secrets and tokens in a password manager or macOS Keychain with `[oauth] client_secrets_command` and the commands under `[oauth.tokens]`. Existing plaintext credentials are not migrated.
- Configure containers and supervised installs without startup scripts: `MSGVAULT_HOME`, `MSGVAULT_BIND_ADDR`, `MSGVAULT_API_PORT` and `MSGVAULT_REMOTE_URL` override config, `iface:NAME` binds to an interface's address, key files mount through `api_key_file`, `MSGVAULT_REMOTE_API_KEY_FILE` and `mcp --http-token-file`, and `msgvault credentials set <id> --from-file` stores provider keys.
- Use msgvault as a Go library through `go.kenn.io/msgvault/pkg/archive`: set up and open SQLite or PostgreSQL archives, run the Slack and Discord importers, purge channels and sources, scope reads per request, and mount the HTTP API in your own server. PostgreSQL-only programs build without CGO.
- Check embedding coverage, running and queued jobs, throughput with an ETA, and per-batch timings with `msgvault embeddings status`, `GET /api/v1/embeddings/status` or MCP `get_embeddings_status`.
- Compare a new binary's expected archive version with the stored one using `schema-version`, then run `migrate` before replacing the executable.
- Anonymous usage telemetry: a daemon ping at startup and once each later UTC day, Web UI opens, screen views at most once per day, session length in four buckets, and counts of searches, empty searches, message opens, manual syncs, displayed errors and failing sources. Events carry the version, commit, OS, architecture and a random install ID, never query text, IDs or archive content. CI runs and non-release builds never send, and the CLI and TUI wait at most 50 ms for pending reports at exit.

### Improvements

- Rerunning `import-whatsapp` on an Apple `ChatStorage.sqlite` reads only chats that changed and writes only new and changed messages, and picks up senders that `LID.sqlite` resolves later. `--full` compares every message, and `--after` and `--before` let a first import fetch recent messages first.
- Repeat `import-emlx` runs skip unchanged Apple Mail files and write less to disk while still noticing late attachments. `--full-reconcile` revisits every file, and `--max-message-bytes` raises the 128 MiB merge limit.
- SQLite metadata searches use substring indexes. Initialization backfills them once, so large archives need extra startup time and disk space.
- Changing owned addresses rechecks only matching messages. SQLite upgrades may take several minutes to build a one-time From-address index.
- Search help explains the fts, vector and hybrid modes, and an empty keyword search suggests `--mode hybrid` when embeddings can answer it. Search adds `--snippet`, `--sort date` for semantic pages and a `filename:` operator.
- `show` aliases `show-message`, which gains `--body-only` and `--strip-quoted`, and `show-thread` reads a conversation oldest first with quoted history removed.
- Root help groups commands by task and starts with the commands to try first. Unknown subcommands under help-only groups exit 1 with suggestions.
- `list-accounts` and `embeddings list` keep working while a sync, import or embedding build runs, showing `pending` for counts that aren't ready.
- A bad value in a setting only the daemon reads, such as `[integrations.kata] endpoint` or `MSGVAULT_API_PORT`, no longer stops other commands. They print a warning and still reach the daemon.
- Cron schedules accept 7 as Sunday and ranges that wrap around, such as `22-2`. A run in an hour skipped for daylight saving starts after the jump, and a schedule in a repeated hour runs once.
- MCP message searches, `search_in_message` and `list_messages` page past offset 1000. `search_by_domains` reports paging and caps pages at 500 rows.
- MCP metadata searches run fewer queries, and a disconnected HTTP MCP client cancels its search on the daemon. `GET /api/v1/search/fast` omits aggregate `stats` unless you set `view_type`.
- Message listings filtered by domain, and relationship cache builds for large group chats, do less database work and use less temporary disk.
- Reply drafts from IMAP and Gmail send from the confirmed alias that received the original message.
- Remote edits update source-owned values on published CardDAV imports while keeping unrelated local values. Edits that would overwrite another owner create a conflict.
- Granola and Circleback save meetings through the shared meeting path, with trimmed names and deduplicated attendees. Run `sync-granola --full` or `sync-circleback --full` to rewrite existing meetings.
- Deduplication prefers copies with native message IDs, thread evidence and an RFC822 Message-ID when earlier rules tie, and `identity discover --provider` includes the signed-in Gmail profile.
- The Google and Microsoft contacts sign-in commands in Settings come in both POSIX shell and Command Prompt forms.
- Vector search, daemon status and Explore coverage say to restart when settings changed after the daemon started.
- On Windows, private folders such as token, export and spool folders are created owner-only from the start.
- Release binaries include gRPC-Go 1.84.0, and container images install Debian's patched PCRE2 package.

### Bug fixes

- On SQLite archives, the CardDAV account upgrade added in 0.21.0 no longer stops `msgvault sync` at startup with "CardDAV account upgrade left dangling references" when unrelated rows have broken references.
- On Linux, saving or editing `config.toml` works on filesystems that don't record file birth time, such as ext4 with 128-byte inodes. Before, every save, settings change and CardDAV account test failed with a config conflict.
- `add-o365` no longer saves a token for a different Microsoft account when sign-in returns no email. When an IMAP sign-in name differs from the mailbox, pass it with `--sign-in`.
- When an IMAP server marks one mailbox as both Sent and Drafts, msgvault treats it as Drafts, so unfinished drafts are no longer counted as sent mail.
- Messages that declare `charset=utf-8` keep their accented characters in the body and search index. Messages archived earlier keep their old text.
- Slack syncs interrupted by the scheduler finish their pass and reach stale channels, so the last successful sync advances.
- On PostgreSQL, channel purge, account removal and exclusive maintenance no longer deadlock with another source's sync.
- **Sync now** and `POST /api/v1/sync/{id}` on a running generic source queue a follow-up run and report `started`, `pending` or `coalesced`. Before, they claimed a sync started when none did, or failed with `503`.
- Contact sync keeps working on CardDAV servers that require `Depth: 0` for sync reports.
- Choosing **Use msgvault version** for a CardDAV conflict no longer duplicates an email you added in msgvault.
- A CardDAV update or unpublish attempted while the Google sign-in is missing goes out after sign-in instead of becoming a conflict.
- Renaming a published person updates the name on the CardDAV card. Run `msgvault sync-carddav` to fix existing publications.
- Adding Calendar to a Gmail token recognizes Google's short and expanded `email` and `profile` scope names.
- Embedding builds finish when some messages contain only invisible text, and embedding passes no longer count successful messages as failed.
- `msgvault backup create` no longer fails with `no active backup freeze with that token` when a cache reader delays SQLite checkpointing.
- `msgvault backup` and `backup restore` read pack blobs larger than 512 MiB on 64-bit systems.
- `import-emlx` restores attachments in Apple Mail messages that mix LF and CRLF line endings, and `msgvault deduplicate` keeps the restored copy over one with placeholder attachments.
- `import-whatsapp` counts and warns about messages it could not add to the search index.
- Beeper syncs stop re-requesting files a bridge reports as missing, scheduled Beeper imports that yield mid-group stop repeating work, and Beeper voice notes from older archives reach Docbank for transcripts.
- Saved Views in the Web UI keep their identity filter when the stored source ID or direction uses a looser form.
- MCP `semantic_search_messages` results include `deleted_at` again, and Claude Desktop accepts the MCP server again when `query_sql` is enabled.
- MCP CardDAV approval prompts summarize inline photos, logos, sounds and keys instead of showing base64.
- `repair-message --audit` stops flagging messages with inline binary attachments after a successful repair.
- Single-message `export-eml` refuses ambiguous provider IDs, and `export-messages` reports missing `--start` and `--end` before contacting the daemon.
- New clients find a keyed daemon that is slow to start instead of failing with `msgvault daemon is already running for this data directory`.
- After a client disconnects during a search that hits a stale vector index, the daemon keeps advising `msgvault daemon restart` instead of a full rebuild.
- Renaming or linking a person over HTTP refreshes the people cache of the archive the daemon serves when `msgvault serve` was started with `--home` or `--config`.
- On Windows, a keyed daemon's first start no longer fails with `provider credential DACL permits inherited access`, and saving provider keys, CardDAV connections or settings no longer fails intermittently.

### Acknowledgements

Thanks to everyone who contributed to this release:

- [@eserie](https://github.com/eserie) for Matrix room archiving, faster repeat WhatsApp imports from Apple devices, and accurate **Sync now** results.
- [@exactmike](https://github.com/exactmike) for starting Microsoft 365 and Outlook.com contacts sync.
- [@freivokh](https://github.com/freivokh) for fixing config saves on Linux filesystems without file birth time.
- [@fucx](https://github.com/fucx) for restoring Apple Mail attachments in messages with mixed line endings.
- [@jr-k](https://github.com/jr-k) for OR searches with `|` and linking many people at once in Relationships.
- [@mariusvniekerk](https://github.com/mariusvniekerk) for cron schedules that handle daylight saving, and patched toolchains for builds.
- [@rodboev](https://github.com/rodboev) for searching recording transcripts, Microsoft 365 contacts sync, quoting archive passages in Kata issues, anonymous telemetry, and Windows startup fixes.
- [@salmonumbrella](https://github.com/salmonumbrella) for Plaud, Twenty, Omi, Chatwoot and Twilio archiving, calendar event control, message tag editing, account merging, and new MCP tools.
- [@wesm](https://github.com/wesm) for using msgvault as a library in other Go programs, Slack archives with public-channel-only tokens, the clickable relationship heatmap, and backup and Slack sync fixes.
- [@X1pheR](https://github.com/X1pheR) for patching PCRE2 in container images.

---

## 0.21.0
<small>2026-10-02</small>

Find your way around the new Web UI, prepare mail and chat drafts, and bring
Microsoft Graph mail and Muesli meetings into your archive. This release also
adds reviewed identity tools for agents and reduces repeated sync and search work.

[GitHub release](https://github.com/kenn-io/msgvault/releases/tag/v0.21.0) ·
[All changes since 0.20.0](https://github.com/kenn-io/msgvault/compare/v0.20.0...v0.21.0)

### Before upgrading

- **Back up your archive.** The first startup updates the database. Affected
  SQLite archives also need a one-time messages-table scan to fill missing
  activity timestamps. See [backup and restore](usage/backup.md).
- **Upgrade clients and daemon together.** API schema **3.0.0** replaces
  token-free identity decisions with reviewed decisions. Integrations must
  fetch a fresh review token and use the `/review/accept` or `/review/reject`
  route. HTTP MCP writes also need `--http-allow-writes`; confirmation-dependent
  writes need MCP protocol **2026-07-28** or newer. See
  [API compatibility](api-server.md#api-compatibility).
- **Check CardDAV API callers.** Omitting `connection` from
  `POST /api/v1/carddav/sync` now syncs all enabled connections. If any are
  enabled, HTTP 200 can include failures; inspect `status` and each result.
  Send `{"connection":"default"}` for the former single-account behavior,
  including manual sync of a disabled default account. See
- **Native Matrix sync.** Add a dedicated read-only Matrix device on any
  homeserver and archive joined-room history with incremental `/sync`
  checkpoints. Messages, edits, redactions, reactions, replies, and
  participants enter the normal chat archive. Encrypted events remain as raw
  placeholders. See [Matrix](usage/matrix.md).

- **CardDAV sync API breaking change:** omitting `connection` from
  `POST /api/v1/carddav/sync` now syncs all enabled connections. With at least one
  enabled connection, it returns HTTP 200 even if every sync fails; API and
  `pkg/client` callers must inspect `status` and each connection's outcome.
  Send `{"connection":"default"}` for the previous single-account HTTP error
  behavior or to sync a disabled default account manually. See
  [connection selection](usage/people-carddav.md#select-connections-through-the-api).
- **Renew audio upload consent.** Docbank audio processing now covers captured
  sources beyond Beeper. Set `all_sources_upload_consent = true` after reviewing
  that scope; the former `upload_consent` no longer permits uploads. Document
  extraction with `include_inline = true` also needs fresh consent. See
  [audio processing](usage/beeper.md#send-audio-to-docbank) and
  [document indexing](https://github.com/kenn-io/msgvault/blob/v0.21.0/docs/usage/document-indexing.md).
- **Allow one full analytics rebuild.** Existing caches need a full rebuild
  before later refreshes can reuse retained data. Existing message embeddings
  remain compatible. Build the optional SQLite search accelerator with
  `msgvault embeddings optimize`; it makes no provider calls. See
  [analytics settings](configuration.md#analytics) and
  [vector search](usage/vector-search.md).

### New features

- Navigate the Web UI through a grouped sidebar and search from any page. Press `/` to
  focus global search. Everything and Files also let you save the current view directly
  from their headers.
- Sync Microsoft 365 and Outlook.com mail through Microsoft Graph with
  `add-o365 --graph` when IMAP is unavailable. Staged deletion supports these accounts,
  including moving messages to Deleted Items and permanent deletion. Deletion requires
  `Mail.ReadWrite` consent and that permission in the app registration.
- Sign in to Microsoft 365 and Teams without a local browser using
  `msgvault add-o365 you@example.com --headless` or
  `msgvault add-teams you@example.com --headless`. msgvault prints a Microsoft URL
  and a code to use on another device.
- Create and manage plain-text Gmail reply drafts, compose fresh IMAP drafts, and
  reply-all to archived mail. Enable drafts for each source. Delegated agents can read,
  edit, and delete managed drafts within their granted account access.
- Forward archived email with its stored attachments using `msgvault draft-forward`.
  msgvault creates an IMAP draft with your note and the original message quoted as text.
  Missing attachments or an exceeded server upload limit prevent draft creation.
- Save draft replies to archived Slack, Teams, and Discord conversations with
  `draft-compose --conversation`. Review, edit, or delete them in msgvault. msgvault
  never sends these replies.
- Place draft replies directly in Beeper Desktop's message box through the draft
  commands after enabling `[[beeper.drafts]]`. msgvault rejects writes when it finds
  unrelated text already there. Text typed between its check and write can still be
  lost.
- Export a conversation's visible emails as numbered `.eml` files with
  `msgvault export-eml <id> --thread -o DIR`. MCP clients can list threads and download
  stored emails and attachments without shell access. PST email exports contain
  reconstructed MIME.
- Import iMazing Messages CSV exports with `import-imazing-csv`, including available
  attachments. Supply `--me` and use `--timezone` when the export's timezone differs
  from your local zone.
- Archive completed Muesli meetings, notes, transcripts, and later edits with
  `add-muesli` and `sync-muesli`. msgvault must run on the Mac containing Muesli. Grant
  the daemon Full Disk Access to read Contacts; meetings still sync without Contacts
  access.
- Link meeting attendees to existing people through email or phone evidence. Names alone
  never establish a match, and conflicting ownership goes to review.
- Export selected meetings as JSON or Markdown context with archive citations and
  optional transcripts. Query recorded action items and meeting activity through the Web
  UI, CLI, HTTP, or read-only MCP tools. Existing archives gain this data without a
  provider resync.
- Show live Kata todos on a person's page through the opt-in `[integrations.kata]`
  connection. Create and unlink tasks in the Web UI, or link existing tasks through the
  CLI and API. Edit and complete tasks in Kata. This requires Kata API schema 0.21.0 or
  later.
- Connect multiple named CardDAV accounts, each with its own credentials, schedule, and
  sync history. Select one with `--connection` or in Settings. `sync-carddav` without a
  connection syncs all enabled connections and exits nonzero on partial failure. Contact
  publication still uses one target.
- Connect CardDAV servers that require Digest authentication or an approved private
  HTTPS destination. Configure `trusted_origin` and `trusted_addresses` locally before
  adding a private destination.
- Accelerate SQLite semantic, hybrid, and similar-message searches with an approximate
  index and exact reranking. Run `msgvault embeddings optimize` to build or resume it
  from stored embeddings without provider calls. Set
  `[vector.search].sqlite_accelerator = "exact"` for exhaustive search.
- Review identity suggestions, which propose linking archived identities to people,
  through the CLI or MCP. MCP also supports person merges and CardDAV writes. Enable
  each capability with its corresponding `--allow-identity-decisions`,
  `--allow-person-merges`, or `--allow-carddav-writes` flag. Each confirmation requires
  user approval.
- Score identity suggestions with the optional Jev service. Scoring is disabled by
  default and requires configuration and consent. `msgvault person scoring status` lists
  the names, email addresses, phone numbers, identifiers, scopes, and matching evidence
  sent to `api.typesafe.ai`. Scores remain advisory and never accept matches or merge
  people.
- Configure people inference with OpenAI, OpenRouter, or Venice presets and explicit
  model, privacy, and consent choices. Setup no longer enables inference just because an
  OpenAI key exists. Codex sign-in and inference remain unavailable in this release.
- Process stored WAV and MP3 recordings from captured sources through Docbank,
  preserving supplied transcripts or using a configured speech-recognition profile.
  Enable `all_sources_upload_consent = true`. Existing Beeper audio users must consent
  again; the former `upload_consent` setting no longer permits uploads.
- Select Slack direct conversations independently with `[slack].dms` and `group_dms`,
  or override either setting for one sync using `--dms` and `--group-dms`. Skipped
  conversations retain their incremental progress.
- Query archive analytics through the advanced MCP `query_sql` tool on supported SQLite
  daemons.
- Compare search rankings with Jev reranking using `msgvault eval --rerank-jev`. This
  sends queries and bounded message text to TypeSafe using `TYPESAFE_API_KEY`. Results
  include quality, latency, usage, and cost measurements, with incomplete usage marked.

Start with the [Web UI](web-ui.md), [source guide](guides/sources.md),
[draft commands](cli-reference.md#draft-reply), or [MCP tools](usage/chat.md).

### Improvements

- Keep querying published analytics while a cache refresh runs in the background.
  `--fresh` requests include writes committed before the request. CLI queries wait when
  a build is required; HTTP and MCP callers receive a build job to poll.
- Refresh analytics with less repeated work. New messages, label changes, and
  identity-link changes reuse retained cache data where possible, including when sync
  overlaps a build. Existing caches require one full rebuild after upgrade.
- Keep scheduled syncs moving under load. Background maintenance yields to queued work
  and resumes saved progress across restarts. Scheduled activity and attachment
  maintenance use one-minute budgets; scheduled Beeper imports use three-minute budgets.
  Status distinguishes queued jobs from running jobs.
- Reduce query work for full-text, semantic, hybrid, and address-filter searches. Large
  People and Domain groupings also avoid the memory exhaustion reproduced with a 512 MB
  limit.
- Reduce CPU time spent preparing messages for embedding builds. Existing vectors remain
  compatible, and no rebuild is required.
- Show readable chat snippets in CLI search tables and fit columns to the terminal
  width. Redirected output preserves full sender and subject or snippet text. Slow
  searches show elapsed time without implying that search waits for concurrent daemon
  work.
- Check full-text index coverage without reading stored message content. Searches show
  an incomplete-results warning when the index needs rebuilding or is rebuilding.
- Read person records through separate scroll areas and organized sections. Populated
  attributes appear near the top, empty fields stay hidden until requested, and linked
  identities explain their service and match origin.
- Show readable statuses and errors across Sources, Operations, Deletions, and Settings.
  Settings remembers its category and applies saved theme or density changes to the open
  tab unless a Display override is active.
- Finish `msgvault setup` without Google credentials by pressing Enter at the credential
  prompt. The wizard then shows IMAP, Microsoft 365, and file-import examples.
- Control implicit daemon startup with `[server].daemon_auto_start = false` when a
  supervisor manages the daemon. CLI commands use a running daemon or return an
  actionable error.
- Discover MCP tools without waiting for archive statistics. Upgrade clients and daemon
  together to API schema 3.0.0, which replaces token-free identity decisions with
  reviewed decisions. HTTP MCP writes also require `--http-allow-writes`, and
  confirmation-dependent writes require MCP protocol 2026-07-28 or newer.
- Diagnose document extraction failures through specific build errors and status
  details. Inline attachments remain excluded by default; enabling
  `attachments.documents.scope.include_inline` requires fresh consent.

- Show better size estimates for Beeper, Slack, and Teams messages. New imports
  count body bytes and supported attachment bytes; older rows keep their recorded
  size until reimported or backfilled.

### Bug fixes

- Preserve PST message identifiers and repair reply chains after importing all folders.
  To repair an earlier import, rerun the same PST with the same account identifier and
  `--no-resume`. Existing messages remain counted as skipped.
- Complete IMAP syncs for supported legacy and damaged Message-IDs without replacing
  archived messages or repeatedly enumerating folders. DavMail messages with empty
  header responses receive a full-header retry to recover identities and labels.
- Skip unchanged partial Apple Mail messages during repeated `import-emlx` runs. Only
  newly restored attachments trigger re-ingestion, and the restored count reports
  attachments added during that run.
- Keep invalid Apple Messages dates from blocking analytics builds. Rerun
  `msgvault import-imessage` without date filters or a message limit to correct an
  earlier import, retaining any original `--db-path` and `--me` options. Undated
  messages remain archived.
- Build analytics caches despite invalid UTF-8, late-occurring quoted fields, or
  pre-1970 messages. Damaged display text uses replacement characters, while damaged
  identities export as unknown. Repair an older damaged cache with
  `msgvault build-cache --full-rebuild`.
- Return complete API JSON when archived subjects, snippets, or names contain invalid
  UTF-8.
- Complete activity updates for affected upgraded SQLite archives with missing message
  timestamps. The first startup after upgrade scans the messages table once to fill
  those timestamps.
- Recover Gmail syncs when quota pauses exceed an individual request timeout. Quota
  retries honor `Retry-After`, cancellation, and the caller's deadline.
- Stop repeatedly downloading Beeper media that the source reports as permanently
  unavailable. Sync and backfill summaries report those files, while temporary failures
  remain eligible for retry.
- Complete repeated person enrichment lookups without failing on reused citations or
  duplicate values. Scheduled lookups stop repeating terminal failures, and disabling a
  profile retains queued work for re-enablement.
- Preserve `--no-default-identity` choices during scheduled sync and re-authorization.
- Give newly promoted people an observed display name when one is available. Contacts
  without names also receive generated full names so vCard publication succeeds.
- Filter Directory by Email, Chat, Meeting, or Other through the Primary channel menu.
  Directory media and file filters also apply.
- Keep cached Files listings usable when a provider resync retains the same attachments.
  Old attachment links no longer trigger endless page requests.
- Preserve files created at a SQLite backup target while the backup is running. msgvault
  returns `backup target already exists` instead of overwriting the competing file.
- Avoid a panic when updating msgvault and restarting a running daemon.
- Load the full MCP tool catalog in strict clients through the corrected Saved View
  schema.
- Complete initial and full Google Contacts syncs. Failed CardDAV requests report
  the upstream status; response excerpts are available at DEBUG level.

If an older version removed queued enrichment work while a profile was disabled,
re-enabling it does not restore that work. Request a
[manual lookup](cli-reference.md#person-enrichment) with a new idempotency key,
or wait for an identity change or claim expiry to queue another lookup.

### Acknowledgements

Thanks to everyone who contributed to this release:

- [@aaronwolen](https://github.com/aaronwolen) for fixing quoted fields in analytics caches and initial Google Contacts sync.
- [@eliemada](https://github.com/eliemada) for preserving legacy IMAP Message-IDs.
- [@exactmike](https://github.com/exactmike) for Microsoft mail sync, deletion, and headless sign-in.
- [@franklintra](https://github.com/franklintra) for recovering empty IMAP header responses.
- [@fucx](https://github.com/fucx) for fixing daemon restart during updates.
- [@mariusvniekerk](https://github.com/mariusvniekerk) for Web pane dividers, vector requests, retries, and backup protection.
- [@metcalfc](https://github.com/metcalfc) for recovering Gmail syncs after quota throttling.
- [@rodboev](https://github.com/rodboev) for mail and chat drafts, audio processing, and archive maintenance.
- [@salmonumbrella](https://github.com/salmonumbrella) for people and meeting workflows, reviewed agent tools, analytics, and scheduling.
- [@shntnu](https://github.com/shntnu) for Slack DM selection and narrower people-fact migration checks.
- [@spf13](https://github.com/spf13) for generating full names for nameless contacts.
- [@wesm](https://github.com/wesm) for Web navigation, search, sync, activity, and documentation.

---

## 0.20.0
<small>2026-09-22</small>

Manage people and relationships, search inside attachments, and bring more of
your communications into the archive. Review the upgrade notes before updating
an existing installation.

[GitHub release](https://github.com/kenn-io/msgvault/releases/tag/v0.20.0) ·
[All changes since 0.19.3](https://github.com/kenn-io/msgvault/compare/v0.19.3...v0.20.0)

### Upgrade and compatibility

- **Back up before opening an existing archive with a newer binary.** SQLite
  schema changes run on writable open. Keep the
  [backup repository](usage/backup.md) outside your archive home. PostgreSQL
  users need their own database backup; see
  [backend limits](architecture/postgresql.md).
- **Upgrade clients and daemon together.** The API crossed the 1.x/2.x
  compatibility boundary; the current schema is **2.26.0**. Analytical
  `/api/v1/people/*` routes moved to `/api/v1/participants/*`. Durable profiles
  moved from `/api/v1/persons/*` to `/api/v1/people/*`. The old paths were
  removed. Clients reject incompatible daemons; authenticated `/api/v1/health`
  reports `api_schema_version`. See
  [daemon migration](guides/daemon-migration.md).
- **Review CardDAV integrations.** Since schema 2.14.0, publication and conflict
  responses use bounded summaries without raw vCards or resource hrefs. Since
  2.25.0, inferred profile changes require approval of the exact card before
  export. Sync skips people awaiting review; direct publication returns HTTP 409
  `carddav_inference_review_required`. Use `person publish <id> --preview` and
  `--approve <token>`, or the matching API routes. See
  [CardDAV review](usage/people-carddav.md#review-inferred-changes-before-they-are-exported).
- **Check embedding status before rebuilding.** Upgrading preserves active
  vectors and converts their coverage records, except for work already awaiting
  re-embedding or an in-flight rebuild. For a matching generation, scheduled
  embedding or `embeddings resume --backstop` fills remaining gaps. A changed
  fingerprint reports `index_stale` and requires
  `embeddings build --full-rebuild --yes`; older fingerprints can be stale even
  with unchanged configuration. See
  [vector upgrades](usage/vector-search.md#upgrading-an-existing-archive).
- **Check people-provider consent.** `person provider status --all` identifies
  checks and consent from an earlier extraction program.
  `person provider reverify NAME --yes` runs a synthetic check and records
  consent for the current program. Historical profiles remain available to
  `status --all` and `revoke --all`. See
  [profile automation](usage/people-automation.md).
- **Review chat media settings.** Rooms with more than 20 participants skip
  media by default. Beeper, Slack, and Teams default to 250 MiB per attachment;
  Discord remains 50 MiB. Explicit size settings stay unchanged. See
  [media policy](configuration.md#media-policy) for overrides and backfill.
- **Remote deletion remains opt-in and preserves your archive.** The invoking
  CLI must enable `[deletion] remote_enabled = true` or set
  `MSGVAULT_ENABLE_REMOTE_DELETE=1`. Both options remain supported. The daemon's
  configuration does not grant another client's consent. Gmail and IMAP move
  mail to Trash by default; `--permanent` requests permanent source deletion. A
  separate local purge removes archived content. See
  [deleting email](usage/deletion.md).

Keyword search and basic browsing do not require a model provider. Optional
features can be enabled after the archive is usable.

### New features

- Manage people in the new Web Directory and TUI People browser. Profiles bring together contact details, custom fields, private Notes, messages, meetings, files, and change history.
- Record organizations, current and past employment, and dated relationships between people. Review uncertain identity matches, merge duplicate profiles, and split mistaken merges while retaining history.
- Browse people by last contact through `msgvault person directory` and MCP. Relationship calendars show contact activity over time.
- Keep tracked profiles current with optional model-assisted updates from archived conversations. Provider setup requires explicit consent and budgets; saved evidence explains profile changes, and pinned facts preserve manual choices.
- Enrich profiles through Exa or SixtyFour using explicitly permitted identity details. External enrichment stays off by default and does not send message bodies or private attributes.
- Catch up with a "Last time we talked" brief that cites archived messages. Briefs require separate enrollment for each person and currently summarize their supported chat and text messages, excluding email, meetings, and your replies.
- Find people by meaning with `msgvault person search`. This requires separate consent for profile embeddings and search queries.
- Sync contacts bidirectionally with a CardDAV address book, including Google Contacts OAuth setup. Publication is explicit per person, conflicts remain reviewable, and profile edits preserve unrelated vCard properties.
- Find a person's files across linked accounts and conversations through the Web Files view, `msgvault person files`, or MCP. Search attachment details, extracted text, or visual content, with links back to the original messages.
- Search text extracted from PDF, CSV, and PPTX attachments. Extraction requires a successful provider capability check, explicit consent, and a manual build. CSV conversion is opt-in, and PPTX requires a verified slide limit.
- Search indexed attachment text by meaning or combine keyword and semantic results. Document embeddings and query uploads require separate consent; default document searches remain local keyword searches.
- Find images and supported MP4 attachments with text or image queries. Visual search requires provider capability checks and consent before archive uploads.
- Preserve conversation context in chat and meeting search with optional Voyage contextual embeddings. The existing embedding method remains the default.
- Filter messages with `list:`, `list-id:`, and `conversation_id:`. Mailing-list views are available in the Web UI and TUI; run `msgvault repair-list-ids --apply` and rebuild the cache to backfill existing mail.
- Compare keyword, semantic, and hybrid search quality with `msgvault eval`, using your own queries and relevance ratings. Reports include ranking quality and query timings in table or JSON form.
- Import EML mailbox trees and Maildir archives directly with `import-eml` and `import-maildir`. Both preserve folder labels and support repeat imports without duplicating archived messages.
- Import Google Groups Takeout MBOX files and ZIPs with `import-mbox --source-type google-groups`. Imports retain group labels, threads, and attachments without treating the group address as your identity.
- Import Slackdump Standard and Mattermost export directories or ZIPs without a live Slack token.
- Import Apple WhatsApp `ChatStorage.sqlite` text conversations, including supported participant names. Media, reactions, and reply relationships remain outside this importer.
- Sync Notion AI Meeting Notes into meeting views and search. Sync retains summaries, notes, and transcripts, retries pending transcripts, and reports Notion's partial 50-meeting discovery window.
- Keep Google Voice Takeout voicemail recordings with their archived messages. Stored audio remains available after the Takeout files move.
- Create, retrieve, edit, and delete plain-text IMAP reply drafts through the CLI. Enable drafts for each source and configure its mailbox first; sending remains in your mail client. `draft-recover` resumes identified interrupted edits or deletions from saved receipts without appending another copy.
- Give an agent account-scoped permission to create reply drafts with `msgvault agent-token`. Delegation requires explicit server configuration and an owner API key. Tokens remain valid until revoked or the daemon restarts.
- Archive remote email images for offline reading with `[sync] archive_remote_images = true`. The feature is off by default because downloads can activate tracking pixels. Backfill existing email separately with `msgvault archive-remote-images --allow-tracking`.
- Authorize Gmail with read-only access using `msgvault add-account <email> --readonly`. Existing write grants require revocation and reauthorization; adding the flag does not narrow an existing grant.
- Start bounded Gmail and IMAP historical imports through the API and retrieve persistent progress and completion status.
- Stage Gmail deletions from search criteria or explicit IDs with `msgvault stage-delete`, including `--dry-run`. Mixed selections stage eligible Gmail messages and report skipped items; each batch remains tied to one source.
- Inspect background work in the new Operations workspace. Filter run history and open outcomes, recovery guidance, and available actions.
- Manage daemon, source, search, and attachment settings in the Web UI or press `,` in the TUI. Web settings include schedule presets, time zones, numeric limits, and masked API-key hints.
- Configure optional search and people providers with `msgvault setup providers`. Use `msgvault setup status` to see missing credentials, checks, consent, and next steps.
- Let MCP clients discover, run, and manage Saved Views, the saved queries created in the Web UI. New people tools expose profiles, recent contacts, saved briefs, and person-specific file search.
- Discover running HTTP MCP listeners with `msgvault mcp status --json`, including their ports and token-file paths without printing tokens.
- Reclaim SQLite space from messages deleted at their source with `msgvault gc`, which requires confirmation and creates a backup by default. Remove embeddings left by hard-deleted messages with `msgvault embeddings prune` without paying for a full embedding rebuild.

### Improvements

- Sync large IMAP accounts incrementally with or without QRESYNC. Unchanged folders avoid full scans, and full enumerations update only changed records. In one 96,000-message Microsoft 365 benchmark, syncing after one message moved drops from 1 hour 46 minutes to 24 seconds.
- Scope embedding builds to selected accounts or named collections. Configure `document_prefix` and `query_prefix` for models that require task instructions; changing either requires `msgvault embeddings build --full-rebuild --yes`.
- Control chat attachment downloads by account, conversation size, and file size. Beeper, Slack, Discord, and Teams now skip downloads in conversations with more than 20 participants by default; set `media_max_participants = 0` to remove that cap.
- Retain larger individual attachments by default in Beeper, Slack, and Teams, with the limit rising to 250 MiB. Discord stays at 50 MiB. Existing files remain stored until you explicitly run `purge-excluded-media`.
- Read HTML email with dark colors and a resizable right-side preview in Everything. A per-message "Use original colors" control restores the sender's presentation.
- Share shorter Web UI links while preserving filters and selected items. Back and Forward retain the full session state, and shared links retain their search mode.
- Open messages in the browser from CLI JSON and MCP results through the new `web_url` field.
- Browse, download, and open individual attachments from the TUI with `e`. Press `s` in email detail to save an `.eml` file on the client machine without overwriting existing files.
- Reuse TUI searches with Up and Down, navigate with `Ctrl+n` and `Ctrl+p`, and select named collections with `A`. Semantic search is available when vector search is enabled.
- Stage the current TUI selection with `d`, or resolve every filter or search match with `D` before confirmation. Set `[data].export_dir` to choose the destination for attachment exports.
- Use curated person names in search, relationship analytics, completion, and message exports. Existing analytics caches require one full rebuild; later name changes refresh derived data without rebuilding message shards.
- Tune daemon query resources with `[analytics] query_memory_limit`, `query_threads`, and `query_temp_limit`. Cache builds now allow up to 32 GB of temporary disk use by default, and `min_rebuild_interval` limits automatic rebuild frequency.
- Select an exact source with `--source-id` for sync, account maintenance, and staged deletion when account names are ambiguous.
- Search retained source-deleted mail with `--deletion-scope deleted` or `any` in keyword searches. Message output includes deletion timestamps, and archived raw email remains exportable.
- Enable remote deletion persistently in the invoking CLI's configuration with `[deletion] remote_enabled = true`. The daemon's own configuration does not grant consent to a remote caller.
- Connect MCP clients using protocol 2026-07-28 with sessionless HTTP discovery. HTTP remains read-only unless explicitly enabled. Clients consuming `aggregate` or `search_by_domains` must read `structuredContent.data`.
- Update API integrations to use `/api/v1/participants` for observed-contact analytics and `/api/v1/people` for saved profiles. The old people-analytics routes and `/api/v1/persons` routes are removed.
- Install through the supported scripts, Homebrew, or release binaries instead of Nix, which is no longer supported. Source builds require Go 1.27.0.

### Bug fixes

- Preserve the local message, raw email, metadata, and attachments when permanently deleting mail from Gmail.
- Reconcile Gmail source deletions after history expires without removing archived content. Incremental sync also retries failed fetches from the latest completed run recorded as incremental.
- Reject cached Gmail credentials that belong to a different mailbox during `add-account`. Gmail and Google OAuth requests now have bounded waits, and authentication errors include complete recovery commands.
- Audit and repair mismatched Gmail snapshots from archives written between February and May 2026 with `repair-message --audit` and `repair-message <id>`.
- Pick up new Teams chat messages after the first sync and archive self-chats. Existing accounts need no migration or reauthorization.
- Store readable Beeper message text instead of HTML markup and check daily for newly available older history. Existing archives repair derived text on the next sync or through `repair-derived --source-type beeper`.
- Preserve Beeper transcript metadata and Discord voice-message flags and waveforms. Existing Discord records support repair with `repair-derived --source-type discord`.
- Retry transient IMAP connection failures and reconnect after dropped connections during label collection. Confirmed mid-sync message removals no longer discard completed progress.
- Refresh archived IMAP content when an edited outgoing message moves to a trusted Sent folder. Servers without advertised folder roles need an account-specific `sync.trusted_imap_sent_mailboxes` setting.
- Recover cached top-level attachments from Apple Mail partial messages without duplicating messages on re-import. Nested attachment restoration remains unsupported.
- Preserve Apple Mail Message-ID values and reply links. Re-import with the same source identifier and `--no-resume`, then run `build-cache --full-rebuild` to repair missing IDs and expose them in SQL and JSON.
- Report unreadable Apple Mail directories instead of treating them as empty archives, including Full Disk Access guidance for macOS permission errors.
- Import PST archives without counting search folders or empty attachment tables as errors.
- Recover usable email text and attachments with malformed content types. When broken MIME structure prevents full parsing, intact headers still preserve identification and threading.
- Prefer more complete duplicate copies when earlier source and eligibility rules tie. Deduplication previews no longer write derived metadata before confirmation.
- Find recipient addresses in older archives through `message_recipients.email_address`. Use `envelope_address` when you need the original header address; the next cache rebuild adds both.
- Recover Web views automatically after initial cache preparation and reduce memory use for ordinary Everything and Files listings. Query failures explain memory or disk limits, and Files offers Retry instead of displaying an unavailable count as zero.
- Keep the daemon discoverable after VM clock changes, preventing a second daemon startup from failing on the existing archive lock.
- Build macOS analytics caches without repeated DuckDB extension code-signature warnings. Account removal also completes unique-attachment cleanup before rebuilding the cache.
- Preserve valid UTF-8 in calendar previews and repair affected historical snippets with `repair-encoding`.
- Register calendars with service-account apps using domain-wide delegation. Missing Calendar permissions or a disabled API report errors without waiting through the full retry budget.
- Import Android WhatsApp databases without the optional group-participant table and confirm the source identity after recoverable import errors. Contact matching requires explicit country codes.
- Repair missing sender details, account-owner attribution, and IMAP labels with `repair-senders`, `repair-identity`, and `repair-labels`. Sender and label repairs preview changes by default.

### Acknowledgements

Thanks to everyone who contributed to this release:

- [@cpcloud](https://github.com/cpcloud) for making identity-index tests independent of platform memory limits.
- [@css521](https://github.com/css521) for handling MCP messages without parameters.
- [@danshapiro](https://github.com/danshapiro) for preserving UTF-8 calendar previews and repairing older snippets.
- [@elviskahoro](https://github.com/elviskahoro) for adding account-scoped embedding builds.
- [@exactmike](https://github.com/exactmike) for improving incremental IMAP and Teams sync, reconnecting IMAP sessions, and repairing labels.
- [@fucx](https://github.com/fucx) for recovering cached attachments from Apple Mail partial messages.
- [@hansn74](https://github.com/hansn74) for adding identity repair, configurable analytics resources, and Calendar service-account support.
- [@jesserobbins](https://github.com/jesserobbins) for fixing CardDAV contact sync with iCloud.
- [@mariusvniekerk](https://github.com/mariusvniekerk) for improving Web Settings and email previews, adding Google Contacts OAuth and browser message links, and maintaining build and API tooling.
- [@mikemikimike](https://github.com/mikemikimike) for preserving the local archive during permanent Gmail deletion.
- [@rodboev](https://github.com/rodboev) for adding managed IMAP drafts and delegated access, recent-contact browsing, CSV and PPTX indexing, and import and repair improvements.
- [@salmonumbrella](https://github.com/salmonumbrella) for building people profiles, relationships, briefs, CardDAV sync, contextual search, and archive browsing and maintenance workflows.
- [@shntnu](https://github.com/shntnu) for adding Apple WhatsApp text imports and updating contributor guidance.
- [@sweenzor](https://github.com/sweenzor) for repairing Beeper message text, older-history sync, and link-preview handling.
- [@ValentinViennot](https://github.com/ValentinViennot) for making Saved Views available to MCP clients.
- [@wesm](https://github.com/wesm) for adding document and visual search, person file retrieval, search evaluation, and improvements to analytics, imports, and documentation.

---

## 0.19.3
<small>2026-08-09</small>

**Improvements**

- Start the API immediately while the analytics cache builds in the background.
- Respect provider rate limits during Circleback syncs.
- Improve daemon job scheduling and meeting import reliability.

**Bug fixes**

- Repair dangling message recipients automatically during database upgrades.
- Prevent keyed-object Circleback insights from blocking sync.
- Treat cooperative embedding scheduler yields as normal instead of job failures.

**Contributors**

- Thanks to [Rusty Shackleford](https://github.com/salmonumbrella) for the
  non-blocking API startup, daemon job and meeting import reliability work, and
  cooperative embedding scheduler fix.
- Thanks to [Matthew Sweeney](https://github.com/sweenzor) for the Circleback
  insight decoding and provider rate-limit fixes.
- Thanks to [Wes McKinney](https://github.com/wesm) for repairing dangling
  message recipients during database upgrades.

---

## 0.19.2
<small>2026-08-08</small>

**Improvements**

- Shows cache-building progress during daemon startup.
- Bounds relationship index builds to improve resource usage and reliability.

**Bug fixes**

- Preserves checksum compatibility for automatic updates.
- Accepts Fastmail pod-scoped JMAP API URLs.

---

## 0.19.1
<small>2026-08-07</small>

**Bug fixes**

- Advance Slack `--limit 1` sweeps beyond the certified overlap window.
- Stop Windows daemons cleanly during releases.
- Recover interrupted releases from existing tags.

---

## 0.19.0
<small>2026-08-07</small>

**New features**

- A new relationships-focused Web UI explores a mixed archive as messages,
  conversations, files, people, and domains. It adds explicit full-text,
  semantic, and hybrid search states; Saved Views; source status; safe deletion
  staging; settings; keyboard navigation; and authenticated remote sessions.
- Slack workspace archiving imports the channels a user belongs to, group DMs,
  direct messages, threads, reactions, mentions, and files through a read-only
  user token. Incremental sync discovers late replies to threads of any age,
  and `backfill-slack-media` retries deferred downloads.
- Discord guild archiving imports bot-visible channels, threads, forum posts,
  edits, deletion state, reaction summaries, and attachments with resumable
  per-container checkpoints. `sync-discord`, bounded compatibility and generic
  exports, scheduled sync, and `backfill-discord-media` cover ongoing archive
  maintenance; personal DMs and user-token automation are intentionally out of
  scope.
- `POST /api/v1/import/meeting` accepts one provider-neutral meeting at a time,
  stores it as a searchable meeting transcript, and updates repeated deliveries
  in place by source identifier and external meeting ID.
- `list-folders` shows selectable IMAP folders and approximate counts.
  Repeatable `--folder` and `--skip-folder` flags on `sync-full` and `sync`
  safely restrict a scan without removing messages or labels learned earlier.
- `export-messages` streams required, bounded time windows as deterministic,
  provider-neutral `msgvault-message-export/1` JSON Lines. A completion trailer
  lets consumers reject interrupted output, and exact source and message-type
  filters keep large mixed archives bounded.
- `GET /api/v1/messages/changes` provides current message snapshots ordered by
  a content-change watermark, with opaque archive-bound cursors and a safe
  completion bound. It is an invalidation feed, not an audit log: multiple
  edits may collapse into one row, and related-table-only changes are outside
  its contract.
- Email sync now enriches already-confirmed source-scoped identities with
  strong evidence from trusted Sent metadata; first-time aliases require
  `identity discover --apply`. `identity discover` previews archived and
  optional Fastmail alias evidence, while `identity import` previews or applies
  text and JSON lists with unambiguous numeric source selection.
- Durable person profiles provide stable IDs, vCard UIDs, explicit participant
  bindings, display-name overrides, and optimistic concurrency. Typed,
  historized person attributes and portable metadata-defined fields are
  available through the CLI, HTTP API, and generated clients. Together with
  the meeting, change-feed, and source-identity additions, these changes
  advance the OpenAPI schema to 1.36.0.
- MCP Streamable HTTP can reuse `[server].api_key` for bearer authentication.
  Authenticated listeners may bind beyond loopback without the insecure
  override, while keyless non-loopback listeners still require an explicit
  `--http-allow-insecure` opt-in.
- The vCard codec now parses, validates, and deterministically renders vCard
  2.1, 3.0, and 4.0 while preserving ordered properties, groups, parameters,
  unknown extensions, legacy encodings, and source spelling. Its IANA registry
  snapshot and coverage declarations are vendored and checkable.
- `[data].loose_attachments = true` keeps newly stored attachments as individual
  files, disables automatic and explicit pack/repack creation, and makes backup
  restore materialize loose files. Existing packs remain readable until the
  operator stops the daemon and runs `unpack-attachments` once.

**Improvements**

- Relationship activity, people, domains, and daily signals now use compact
  Parquet indexes. The Relationships workspace and person/domain/file grouping
  stay within the daemon's interactive memory budget on multi-million-message
  archives; upgrading an existing SQLite cache triggers one full rebuild.
- Email ingestion rejects missing, malformed, and implausible canonical dates
  outside 1990 through 30 days in the future, then falls back through the oldest
  plausible `Received` timestamp and source metadata. `repair-dates` previews
  the same rules and `--apply` records an audit ledger before refreshing the
  analytics cache.
- The official Docker image now includes the SQLite vector extension, so
  SQLite-backed semantic and hybrid search can be enabled without rebuilding
  the container.
- `[microsoft].redirect_uri` can override the Microsoft 365 and Teams OAuth
  callback when the application registration requires a custom URI.
- The repeatable IMAP sync flags are now singular: `--folder` and
  `--skip-folder`.
- Background lifecycle management is standardized under `msgvault daemon`
  with `start`, `status`, `stop`, and `restart`; `msgvault serve` is the
  foreground Web UI/API and scheduler. The old `serve` lifecycle forms remain
  hidden compatibility aliases.
- Analytics cache builds stage and verify every dataset before publishing it
  under one lock, with `_last_sync.json` written last as the commit marker.
  Failed exports retain the previous committed cache, while interrupted
  publication is rejected and repaired instead of exposing mixed Parquet data.
- Newly generated NAS Compose bundles use `pull_policy: always` for the moving
  GHCR `latest` tag. A restart still reuses the installed image; reconcile with
  `docker compose up -d` or explicitly pull before restarting older bundles.

**Bug fixes**

- `add-beeper` now registers networks Beeper Desktop serves natively rather
  than through a bridge, such as iMessage. Beeper omits those accounts from its
  accounts API, so they are found from chat data instead and then sync, resume,
  and filter like any other Beeper source. Re-run `add-beeper` on an existing
  install to pick them up.
- Daemon-backed CLI, TUI, MCP, statistics, and backup operations now wait for
  completion or caller cancellation instead of failing at fixed HTTP or server
  deadlines on slow storage. Local daemon authentication uses the lightweight
  authenticated health endpoint, while connection setup, browser traffic, and
  ordinary API clients retain protective timeouts.
- Daemon runtime-record cleanup now requires a probe-confirmed identity
  mismatch before deletion, tolerates small creation-time clock skew, and lets
  a live daemon republish a missing record. This prevents false local-writer
  conflicts during later operations such as backup. After larger guest clock
  steps, runtime-secret proofs keep daemon discovery, authenticated reads, and
  shutdown working without authorizing OS signals to a mismatched PID.
- Full message detail, including MCP `get_message`, restores chat senders from
  `messages.sender_id` when a direct message has no explicit `from` recipient
  row. Explicit email sender rows remain authoritative.
- MBOX imports recover dates whose header value gained a trailing continuation
  artifact and accept weekday plus US month-day ordering.
- `deduplicate --content-hash` batches RFC822 duplicate-group reads and uses a
  supporting index instead of issuing one unindexed query per group, avoiding
  planning timeouts on large archives.
- Generic and Discord compatibility exports use stable keyset reads, the same
  sender precedence as message APIs, and outer source constraints when scanning
  conversations, avoiding rescans, skipped rows, and unrelated archive work.
- Repeated source-deletion observations preserve the original tombstone time
  and no longer bump a message's content-change watermark until its state
  actually changes.
- Canceled maintenance transactions preserve the caller's cancellation error
  when `database/sql` has already rolled the transaction back, without masking
  substantive commit failures.
- Granola accepts exact date-only values for note, calendar, and transcript
  timestamps and normalizes them to midnight UTC instead of dropping the note.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for the Web UI, bounded
  message export, transactional analytics cache, daemon lifecycle and slow-I/O
  work, Docker deployment freshness, and release documentation infrastructure.
- Thanks to [Rusty Shackleford](https://github.com/salmonumbrella) for source
  identity discovery, durable person profiles and typed attributes, generic
  meeting ingestion, MCP bearer authentication, the vCard codec, Beeper account
  discovery, and direct-message sender hydration.
- Thanks to [Matt Richmond](https://github.com/m-j-r) for Slack workspace
  archiving, reply discovery, media handling, and Granola test portability.
- Thanks to [Matthew Farrellee](https://github.com/mattf) for IMAP folder
  discovery and filtering, the singular sync flags, configurable Microsoft
  OAuth redirects, and error-handling cleanup.
- Thanks to [Jesse Robbins](https://github.com/jesserobbins) for date recovery
  and repair, scalable duplicate planning, and the relationship-query fan-out
  work incorporated into the memory-bounded index.
- Thanks to [danshapiro](https://github.com/danshapiro) for the message change
  feed, idempotent source-deletion tombstones, daemon runtime-record safety,
  schema-copy robustness, and faster PostgreSQL tests.
- Thanks to [Nicholas Wang](https://github.com/nicwn) for enabling SQLite vector
  search in the Docker image.
- Thanks to [Martin Schürrer](https://github.com/MSch) for the loose-files-only
  attachment storage mode.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for accepting
  date-only Granola timestamps.
- Thanks to [Matthew Jacobs](https://github.com/mjacobs) for keeping PostgreSQL
  CI coverage on reliable hosted runners.

---

## 0.18.0
<small>2026-07-14</small>

**New features**

- Granola and Circleback meeting notes, summaries, action items, and
  transcripts can be synced into the archive and browsed in a new read-only
  Meetings mode in the TUI. Meeting records are searchable with
  `message_type:meeting_transcript`, and scheduled sync is supported through
  `[[granola]]` and `[[circleback]]` configuration.
- Beeper Desktop chat archiving registers each bridged network as a separate
  source, incrementally syncs messages, reactions, edits, and deletions, and
  downloads media into the attachment store. Interrupted history backfills
  resume, and `backfill-beeper-media` retries pending downloads.
- `msgvault skills install` installs bundled read-only agent skills for search,
  attachment, and analytics workflows into Claude Code and Codex;
  `msgvault skills uninstall` removes generated copies.
- MCP search now has explicit `search_metadata`, `search_message_bodies`, and
  `semantic_search_messages` tools. `search_in_message` finds literal matches
  with raw-body offsets inside one message. The former combined
  `search_messages` tool remains as a deprecated compatibility wrapper.
- MCP `list_messages` accepts a `conversation_id` filter for listing one
  conversation or thread.
- The daemon HTTP API schema is now 1.3.0 and supports `scope=body` on deep
  search so daemon-backed clients can require an exact body-only response;
  bounded excerpts are returned in an ID-keyed `body_contexts` companion.
- `GET /api/v1/attachments/{hash}/content` streams archived attachment bytes
  by SHA-256 content hash; message details expose the hash needed to call it.
- Windows users can build natively with `scripts/build.ps1` on AMD64 or ARM64.
  Releases now include a native Windows ARM64 package with DuckDB analytics and
  Parquet cache support.

**Improvements**

- Attachment storage now supports sealed, immutable content-addressed packs
  while remaining compatible with loose files. `pack-attachments` migrates
  eligible loose content, `repack-attachments` reclaims dead pack space, and
  `unpack-attachments` restores loose files for downgrade or recovery.
- Backup snapshots now use Kit's pack-based backup engine. Restore installs
  compatible attachment packs directly by default, still SHA-256 verifies
  every selected attachment, and falls back to loose files for incompatible or
  oversized content; `--loose-attachments` forces loose restoration.
- Attachment exports, backup capture, HTTP downloads, and other consumers
  stream packed or loose content instead of buffering whole attachments in
  memory.
- SQLite's full `PRAGMA integrity_check` is now opt-in during restore through
  `--integrity-check`; page hashes, content hashes, and manifest-statistics
  verification remain enabled for every restore.
- Apple Mail import recognizes `.partial.emlx` files whose bodies are present
  but attachments have not been cached. A complete `N.emlx` copy takes
  precedence over `N.partial.emlx` when both exist.
- PostgreSQL full-text indexes use a versioned field layout so stale indexes
  are detected and must be backfilled before body-only search.

**Bug fixes**

- IMAP folder `UIDVALIDITY` / `UIDNEXT` high water marks are now supported on
  servers that advertise an `\All` mailbox and are persisted as each folder is
  safely ingested. Interrupted, limited, or partially failed folders do not
  advance, so later fast syncs can skip unchanged folders without missing mail.
- Local daemon discovery works when the msgvault home or configured data
  directory is a symlink, restoring the path layouts supported before 0.17.0
  while retaining ownership and permission checks on the resolved directory.
- Metadata-only and body-only search scopes are enforced consistently across
  SQLite, PostgreSQL, DuckDB, and daemon-backed MCP sessions. Counts and
  aggregate statistics use the same predicates, and body excerpts remain
  bounded and UTF-8-safe.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for the Kit backup and
  packed-attachment storage work, agent skills, Apple Mail partial-message
  import, native Windows builds and ARM64 releases, and symlink-safe daemon
  discovery.
- Thanks to [endolith](https://github.com/endolith) for the MCP search tools,
  in-message search, and consistent metadata/body search scopes.
- Thanks to [Rob Elkin](https://github.com/robelkin) for attachment retrieval
  by content hash through the HTTP API and generated Go client.
- Thanks to [Matthew Sweeney](https://github.com/sweenzor) for Beeper Desktop
  archiving and Granola/Circleback meeting sync and TUI browsing.
- Thanks to [Jesse Vincent](https://github.com/obra) for correct IMAP folder
  high water marks and fast sync on servers with an `\All` mailbox.

---

## 0.17.1
<small>2026-07-06</small>

**New features**

- Deletion staging endpoints on the HTTP API (schema 1.2.0):
  `POST /api/v1/deletions` stages messages by filter and/or message IDs with
  server-side Gmail-ID resolution and a `dry_run` preview,
  `GET /api/v1/deletions` lists staged manifests by status, and
  `DELETE /api/v1/deletions/{id}` cancels a pending or in-progress manifest.
  Execution still happens only through `delete-staged`.
- The generated Go client includes deletion staging support through
  `StageDeletion`, including both dry-run (`200`) and create (`201`)
  responses.
- `msgvault search` now reports full-text index readiness while the daemon is
  checking or rebuilding the CLI search index, with long-running searches
  showing the daemon activity they are waiting on.

**Improvements**

- CLI search no longer waits for the full-text index completeness probe or
  backfill before returning results. Index checks and backfills run in the
  background, and responses identify when results may be incomplete until the
  index catches up.
- SQLite archives now index deletion timestamps so daemon cold starts avoid
  full-table deletion checks while deciding whether the analytics cache is
  stale.
- Automated dependency updates now use Renovate, and project dependencies were
  refreshed.

**Bug fixes**

- IMAP UID enumeration now constrains searches to fetchable UID ranges and
  raw fetches no longer depend on fragile `ENVELOPE` parsing, improving
  robustness on servers such as iCloud IMAP.
- API-staged deletion manifests now reject empty or unknown filter input,
  enforce single-account selections, record the raw staging request, and avoid
  same-second manifest ID collisions.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for the deletion staging
  API and client support, non-blocking CLI search status reporting, deletion
  timestamp indexes, and dependency refresh.
- Thanks to [Tim Kersten](https://github.com/io41) for the IMAP UID
  enumeration and raw-fetch robustness fixes.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
  migrating automated dependency updates to Renovate.

---

## 0.17.0
<small>2026-07-04</small>

**New features**

- `msgvault backup` adds incremental, verifiable archive snapshots with
  `init`, `create`, `list`, `verify`, and `restore`. Snapshots capture the
  SQLite database, attachments, deletion audit files, and optional config/token
  extras into an append-only repository with byte-level verification.
- Google Calendar archive support via `msgvault add-calendar` and
  `msgvault sync-calendar`, including read-only event sync, recurring series,
  cancellations, scheduled `[[gcal]]` sync, and search with
  `--message-type calendar_event`.
- Microsoft Teams archive support via delegated Microsoft Graph sync.
  `msgvault add-teams` authorizes Graph access, `msgvault sync-teams` imports
  chats and channels, Teams messages are stored with `message_type = teams`,
  and `backfill-teams-media` can re-fetch hosted inline media for already
  imported messages.
- Search and query paths now understand message-type scoping. Local search
  accepts `message_type:` / `message_type=` query operators and the
  `--message-type` flag; HTTP, MCP, aggregate, and SQL-backed query surfaces
  expose the stored `message_type` so email, calendar events, text messages,
  Teams messages, and other imported records can be separated cleanly.
- Scoped embedding builds can restrict a vector generation to selected message
  types through `[vector.embed.scope].message_types`, with vector/hybrid search
  rejecting incompatible unscoped queries instead of treating a partial index as
  complete.
- The HTTP API is now generated through Huma with a checked-in OpenAPI contract
  (`msgvault openapi`, `/openapi.json`) and a generated Go client under
  `pkg/client`.
- Archive-access CLI commands now route through a msgvault daemon (the
  configured remote server, or a local background daemon that starts on
  demand and idles out after `[server].daemon_idle_timeout`). The daemon is
  the single archive writer: concurrent operations queue with a visible
  `Waiting:` message, read-only commands run immediately, and scheduled
  syncs yield to interactive commands. See the
  [Daemon Migration Guide](/docs/guides/daemon-migration/).
- Daemon lifecycle management via `msgvault serve start|status|stop|restart`,
  with automatic restart of older local daemons on binary upgrade
  (`[server].daemon_auto_restart`).

**Improvements**

- IMAP resyncs skip unchanged folders using the mailbox `UIDVALIDITY` and
  `UIDNEXT` values captured after the previous completed sync.
- `msgvault serve stop` now explains long shutdown waits by reporting the
  daemon operation it is waiting for and periodically printing elapsed wait
  updates.
- MCP `get_message` returns large message bodies in windows instead of
  returning the whole body in one response.
- Vector embedding maintenance no longer uses a separate pending queue.
  Coverage is tracked per message with `embed_gen`, so rebuilds, repairs, and
  daemon top-ups all share the same scan-and-fill path.
- Full-sync batch errors are counted and persisted on the sync run, making
  source status and diagnostics more accurate after partial failures.
- The documentation site now lives in the repository, including CLI, API,
  setup, backup, calendar, daemon, PostgreSQL, and vector-search docs plus the
  docs build/check scripts.
- macOS users can install through Homebrew with `brew install msgvault`.
- The TUI migration to Bubble Tea v2 is complete.

**Deprecations**

- `tui --force-sql`, `tui --no-cache-build`, `tui --no-sqlite-scanner`,
  `mcp --force-sql`, and `mcp --no-sqlite-scanner` are deprecated (removal
  planned for a later release); engine and cache selection moved to the
  `[analytics]` config section.

**Bug fixes**

- MCP list/search requests now reject Gmail-only `list:` / `List-ID` search
  operators instead of treating them as local full-text terms.
- DuckDB query engines re-probe Parquet schema columns when the cache is
  rebuilt or replaced underneath a running process.
- Empty `subject:` and empty text search terms no longer match every message.
- Facebook Messenger imports preserve multiple attachments on one message
  instead of collapsing them into a single row.
- Imported message and reaction timestamps are normalized to UTC.
- TUI startup avoids mixed SQLite access while the daemon owns archive writes.
- API server documentation no longer overflows its sidebar on narrow layouts.
- Release publishing and the Nix update flow were corrected for the new module
  and release packaging.

**Acknowledgements**

- Thanks to [Wes McKinney](https://github.com/wesm) for the backup repository
  commands, daemon-only CLI routing, daemon lifecycle/status improvements,
  IMAP folder-state skipping, the in-repo documentation site, OpenAPI/client
  generation, API docs polish, TUI startup fix, and release/Nix publishing
  fixes.
- Thanks to [danshapiro](https://github.com/danshapiro) for Google Calendar
  sync, message-type filters, scoped embedding builds, and persisted full-sync
  batch error counts.
- Thanks to [Nat Torkington](https://github.com/njt) for Microsoft Teams
  ingestion and the Facebook Messenger multi-attachment fix.
- Thanks to [Yuriy Grinberg](https://github.com/webgress) for replacing the
  pending embedding queue with per-message embedding generations.
- Thanks to [endolith](https://github.com/endolith) for windowed MCP message
  body reads.
- Thanks to [Lazare Rossillon](https://github.com/Lazare-42) for re-probing
  Parquet schemas when the analytics cache changes underneath a running query
  engine.
- Thanks to [Matthew Sweeney](https://github.com/sweenzor) for the Homebrew
  installation instructions.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for
  finishing the Bubble Tea v2 TUI migration.

---

## 0.16.0
<small>2026-06-18</small>

**New features**

- PostgreSQL backend with pgvector support for semantic and hybrid search.
- Source sync status endpoint in the HTTP API.
- Pagination for MCP `search_messages` and `list_messages`.

**Improvements**

- Record per-item sync errors so failed imports and fetch/ingest/delete failures are visible without treating an entire run as opaque.
- Upgrade DuckDB support to DuckDB 1.5.4 via `duckdb-go/v2`.
- Improve search/query behavior across MCP pagination, full-text query sanitization, and backend compatibility.
- Update packaging and release metadata for 0.16.0.
- Update stale project URLs to the `kenn-io/msgvault` location.

**Bug fixes**

- Prevent WAL corruption by isolating DuckDB's SQLite usage from the daemon.
- Fix Linux release builds by correcting the DuckDB link.
- Harden SyncTech SMS Backup & Restore Drive sync lifecycle handling.
- Tolerate null source import checksums.

**Acknowledgements**

- Thanks to [Yuriy Grinberg](https://github.com/webgress) for the PostgreSQL backend and pgvector semantic/hybrid search support.
- Thanks to [danshapiro](https://github.com/danshapiro) for source sync status, per-item sync diagnostics, SyncTech Drive lifecycle hardening, and null-checksum handling.
- Thanks to [Matthew Sweeney](https://github.com/sweenzor) for the DuckDB 1.5.4 / `duckdb-go/v2` migration and stale URL cleanup.
- Thanks to [endolith](https://github.com/endolith) for MCP pagination on `search_messages` and `list_messages`.
- Thanks to [Jesse Robbins](https://github.com/jesserobbins) for improving the AFM vector-search docs and correcting the accounts, identities, collections, and deduplication documentation for the shipped 0.16.0 behavior.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for isolating DuckDB's SQLite usage from the daemon to prevent WAL corruption.
- Thanks to [Wes McKinney](https://github.com/wesm) for the Linux release-build fix and 0.16.0 packaging/release metadata updates.

---

## 0.15.2
<small>2026-06-10</small>

**New features**

- Add `msgvault verify --json` for machine-readable verification results.

**Bug fixes**

- Escape FTS5 metacharacters in hybrid search queries to prevent search failures.
- Fix Windows installer redirects in PowerShell 5.x and improve arm64 fallback handling.

**Improvements**

- Update minor and patch dependencies.

**Acknowledgements**

- Thanks to [Carlos de la Lama-Noriega](https://github.com/cdelalama) for adding machine-readable `verify` output.
- Thanks to [Frederic Masi](https://github.com/fmasi) for fixing hybrid search failures with FTS5 metacharacters.
- Thanks to [Wes McKinney](https://github.com/wesm) for fixing Windows installer redirects and arm64 fallback handling.

---

## 0.15.0
<small>2026-05-28</small>

**New features**

- Microsoft Outlook PST archive import via `msgvault import-pst`, including folder labels, attachments, resumable checkpoints, and automatic skipping of non-email PST items.
- Facebook Messenger Download Your Information import via `msgvault import-messenger`, with JSON and HTML export support.
- SyncTech SMS Backup & Restore import via `msgvault import-synctech-sms`, plus Google Drive source configuration and one-shot sync commands for scheduled Android backups.
- Per-account identities, named collections, scoped search/stats, and reversible deduplication workflows across accounts and collections.
- Google service account support for Workspace domain-wide delegation, including per-app service account keys.
- Message detail API responses now expose `body_html`, and inline image MIME parts can be fetched through a dedicated inline endpoint.
- MCP StreamableHTTP transport with `msgvault mcp --http`.
- MCP `search_by_domains` tool for finding messages where any participant belongs to one of several domains.

**Improvements**

- Vector embedding management is consolidated under a single `msgvault embeddings` command, with `build`, `resume`, `list`, `activate`, and `retire` subcommands covering the full index-generation lifecycle. `msgvault build-embeddings` still works as a deprecated alias for `msgvault embeddings build`.
- Long messages are split into embedding chunks instead of being truncated to a single input.
- Embedding preprocessing now handles HTML bodies, base64/data blobs, URL tracking parameters, and whitespace cleanup more aggressively.
- Embedding progress reporting has steadier ETA handling, per-character timing, and better behavior when failed batches are downshifted.
- SQLite full-text search ranking better matches the weighting used by PostgreSQL-backed paths.
- iMessage imports can backfill participant display names from vCard contacts.
- Scheduled sync dispatch now resolves source type and supports IMAP sources as well as Gmail. `msgvault serve` can also schedule SyncTech SMS Backup & Restore Drive sources.
- SQLite sync paths are more durable and treat transient network failures as retryable scheduled-sync skips.
- Routine CLI command errors no longer print the full help output.
- Update checks avoid unnecessary GitHub API rate-limit pressure.
- Switch the Go module path to `go.kenn.io/msgvault`.

**Bug fixes**

- Domain-based search results now hide locally deleted rows.
- SQL slow/error logging includes query arguments and reports accurate streaming query durations.
- Embedding skips rows that become empty after preprocessing and surfaces API 4xx response bodies for easier troubleshooting.
- PST imports namespace source message IDs per archive so messages from different PST files no longer collide.

**Acknowledgements**

- Thanks to [Matthew C Roberts](https://github.com/YourEconProf) for the Microsoft Outlook PST importer, including attachment handling, folder labels, checkpoints, and PST item filtering.
- Thanks to [Jesse Robbins](https://github.com/jesserobbins) for Facebook Messenger import support, the accounts/identities/collections/deduplication work, and several embedding progress and logging improvements.
- Thanks to [danshapiro](https://github.com/danshapiro) for the SyncTech SMS Backup & Restore importer and Google Drive source workflow.
- Thanks to [hansn74](https://github.com/hansn74) for Google service account support, MCP StreamableHTTP transport, multi-domain participant search, long-message embedding chunking, and expanded embedding preprocessing.
- Thanks to [Yuriy Grinberg](https://github.com/webgress) for the PostgreSQL dialect refactor work and SQLite FTS5 ranking improvements.
- Thanks to [Rob Elkin](https://github.com/robelkin) for SQLite sync durability hardening and better handling of transient scheduled-sync network failures.
- Thanks to [Franklin](https://github.com/franklintra) for scheduled-sync dispatch by source type, including IMAP support.
- Thanks to [Boris Jabes](https://github.com/bjabes) for iMessage display-name backfill from vCard contacts.
- Thanks to [sarcasticbird](https://github.com/sarcasticbird) for exposing HTML email bodies and inline MIME parts through the API.
- Thanks to [Phillip Cloud](https://github.com/cpcloud) for the golangci-lint v2 migration, broad linter cleanup, command error-output polish, and Nix flake restructuring.
- Thanks to [Marius van Niekerk](https://github.com/mariusvniekerk) for the `go.kenn.io/msgvault` module path migration and embedding-generation lifecycle command work.
- Thanks to [Wes McKinney](https://github.com/wesm) for PST source-message ID namespacing, update-check rate-limit avoidance, Docker CI speedups, and the Go test-suite migration to testify.

---

## 0.14
<small>2026-04-21</small>

**New features**

- **Vector search (semantic and hybrid).** msgvault can now embed your archive using a configured OpenAI-compatible embedding endpoint (Ollama, llama.cpp `server`, LM Studio, etc.) and search it by meaning, not just keywords. `msgvault search --mode vector` runs pure semantic search; `--mode hybrid` fuses BM25 and vector similarity via Reciprocal Rank Fusion. Exposed through local CLI search (`msgvault search`), the HTTP API (`GET /api/v1/search?mode=vector|hybrid`), and the MCP server (`search_messages` mode argument plus a new `find_similar_messages` tool). See [Vector Search](/docs/usage/vector-search/).
- `msgvault build-embeddings` command to generate and maintain the local vector index. Incremental by default; `--full-rebuild` creates a new generation and atomically activates it once coverage reaches zero. Same-model rebuilds keep answering against the previous active generation while the new one is built, with active-generation top-ups frozen until activation; model or dimension changes return `index_stale` until activation.
- Background embedding via the daemon scheduler. A new `[vector.embed.schedule]` config block drives the embed worker on cron and/or after every successful scheduled sync, so `msgvault serve` can keep the vector index current without manual intervention.
- `/api/v1/stats` gains a `vector_search` sub-object reporting the active generation, any in-flight rebuild, and the actionable missing embedding count for the generation the worker will target next.
- `msgvault rebuild-fts` command to rebuild the SQLite FTS5 shadow table after corruption.

**Improvements**

- `search` command gains `--mode fts|vector|hybrid` and `--explain` flags. `--explain` includes per-signal scores (RRF, BM25, vector) in table and JSON output for ranking inspection.
- Configuration gains a full `[vector]` block with sub-tables for the embedding endpoint, message preprocessing, hybrid ranking, and the embed scheduler. See [Configuration: vector](/docs/configuration/#vector).
- `remove-account` deletes attachment files from disk when they were unique to the removed account. Files shared across multiple accounts are preserved automatically, and an in-progress sync on any account skips file deletion to avoid racing new attachment writes.

**Bug fixes**

- `remove-account` no longer leaves orphaned attachment files on disk after an account's database rows are removed.

**Acknowledgements**

- Thanks to [Yuriy Grinberg](https://github.com/webgress) for the first PostgreSQL dialect refactor, which laid groundwork for alternative storage backends.
- Thanks to [Matthew C Roberts](https://github.com/YourEconProf) for making `remove-account` clean up unshared attachment files safely.
- Thanks to [Wes McKinney](https://github.com/wesm) for semantic and hybrid vector search, the embedding-generation workflow, background embedding scheduler, and the FTS5 rebuild recovery command.

---

## 0.13.1
<small>2026-04-15</small>

**Bug fixes**

- Fix importing older WhatsApp `msgstore.db` backups.

---

## 0.13
<small>2026-04-14</small>

**New features**

- Structured file logging with per-run correlation IDs. Every CLI invocation gets a unique `run_id` on every log line, making it easy to trace a single run across shared log files. New `msgvault logs` command for viewing and tailing logs. File logging is opt-in; see [Configuration: Log](/docs/configuration/#log) for setup.

**Improvements**

- The terminal UI inherits your terminal background colors instead of forcing its own, so custom terminal themes (Dracula, Solarized, Nord, etc.) work naturally.

**Bug fixes**

- Improve full-text search performance across local archives.
- Improve terminal UI stability during rapid interactions (fix race condition where switching views could briefly show stale data).

**Acknowledgements**

- Thanks to [Jesse Robbins](https://github.com/jesserobbins) for structured file logging with per-run correlation IDs, plus the full-text search performance fix and TUI race-condition fix.
- Thanks to [Wes McKinney](https://github.com/wesm) for making the TUI inherit terminal background colors.

---

## 0.12.1
<small>2026-04-10</small>

**New features**

- Shell completion via `msgvault completion` for Bash, Zsh, Fish, and PowerShell.
- `MSGVAULT_IMAP_PASSWORD` environment variable and stdin piping for non-interactive `add-imap` (Docker, CI).
- Advanced search: word-boundary regex matching replaces ILIKE substring matching across all search paths, and FTS5 prefix search for the SQLite full-text index.
- Expanded store API with structured query parsing for search (`SearchMessagesQuery`).

**Improvements**

- Search result quality: text matching switched from ILIKE to word-boundary regex, reducing false positives from substring matches. SQLite aggregate sort ties are broken deterministically by key.
- Nix flake packaging metadata updated for 0.12.1.
- Docker image switched to `wolfi-base` with `libstdc++` for CGO/DuckDB compatibility, non-root user, and health check.

**Bug fixes**

- IMAP label handling: standard folders (Sent, Drafts, Trash, Junk, etc.) are now classified as system labels via RFC 6154 attributes and fallback name matching.
- `import-mbox` accepts plain mbox files with any extension (ZIP entries still require `.mbox`/`.mbx`), `--label` is repeatable/comma-separated, and re-imports update labels on existing messages instead of silently skipping.
- API search now uses the full structured query parser (operators like `from:`, `subject:`, date/size filters) instead of plain-text matching.
- `completion` command registered correctly in the CLI command tree.

**Acknowledgements**

- Thanks to [Jesse Robbins](https://github.com/jesserobbins) for the advanced search work across regex matching, FTS5 prefix search, snippets, deterministic sorting, and related search-quality improvements.
- Thanks to [Wes McKinney](https://github.com/wesm) for the completion-command registration fix, IMAP label handling fixes, MBOX import fixes, API structured-query search fix, and Docker image update.

---

## 0.12
<small>2026-04-09</small>

**New features**

- SQL query interface via `msgvault query`. Run arbitrary SQL against DuckDB over Parquet with `--format json|csv|table`. See [SQL Queries](/docs/usage/querying/).
- Microsoft 365 OAuth2 support via `msgvault add-o365` for Outlook.com and organizational accounts. Auto-detects personal vs. org IMAP hosts.
- Text message import: `import-whatsapp`, `import-imessage`, and `import-gvoice` for WhatsApp, iMessage, and Google Voice. See [Text Messages](/docs/usage/text-messages/).
- TUI text mode: press `m` to toggle between Email and Texts for browsing imported text conversations.
- `--after` and `--before` date filters for `sync-full` with IMAP accounts.
- CC and BCC recipients exposed in the message API responses.
- Claude Code skill for querying the archive via SQL views.

**Improvements**

- `delete-staged` now supports IMAP accounts (uses `UID STORE \Deleted` + `UID EXPUNGE`).
- Analytics cache is automatically rebuilt after write operations (sync, import, delete-staged) so stats stay current.
- `msgvault query` auto-rebuilds a stale cache before executing SQL.
- Improved archive query views and text-message search support.

**Bug fixes**

- `from:domain.com` search now matches domain patterns automatically for common TLDs. Uncommon TLDs still require the explicit `@` prefix (`from:@brand.pizza`).
- Wait for the IMAP server greeting before authenticating, fixing `unexpected EOF` errors with OAuth proxies.
- Fix label name conflict handling when ensuring Gmail labels (use `ON CONFLICT` upsert).
- Open the MCP database in read-only mode to prevent concurrent session hangs when multiple AI sessions query the archive.

**Acknowledgements**

- Thanks to [Matthew C Roberts](https://github.com/YourEconProf) for Microsoft 365 OAuth2 IMAP support.
- Thanks to [dominic](https://github.com/DominicHolmes) for adding IMAP support to `delete-staged`.
- Thanks to [danshapiro](https://github.com/danshapiro) for exposing CC and BCC recipients in message API responses.
- Thanks to [arunim1](https://github.com/arunim1) for adding `--after` and `--before` date filtering to IMAP sync.
- Thanks to [hansn74](https://github.com/hansn74) for the `from:domain.com` domain-pattern search fix.
- Thanks to [Shantanu Singh](https://github.com/shntnu) for Nix dev-shell setup improvements.
- Thanks to [Wes McKinney](https://github.com/wesm) for the SQL query interface, Claude Code skill, text-message imports, cache rebuilds after writes, MCP read-only database mode, IMAP greeting handling, and label-conflict fix.

---

## 0.11
<small>2026-03-24</small>

**New features**

- Support multiple Google OAuth apps for Google Workspace organizations.
- Add `source_conversation_id` to `search` and `show-message` JSON output.

**Improvements**

- Show masked IMAP passwords with `*` while typing during account setup.
- Better protect local data and cache handling when SQLite state is corrupted or analytics cache data is empty.

**Bug fixes**

- Fix IMAP host parsing for IPv6 addresses in `add-imap`.
- Improve IMAP compatibility by removing `ESEARCH RETURN (ALL)` for IMAP4rev1 servers.

**Acknowledgements**

- Thanks to [Rob Elkin](https://github.com/robelkin) for protecting local data paths when SQLite state is corrupted or analytics cache data is empty.
- Thanks to [Jason Kuhrt](https://github.com/jasonkuhrt) for exposing `source_conversation_id` in CLI JSON output.
- Thanks to [Alexander Mangel](https://github.com/Cygnusfear) for improving IMAP4rev1 compatibility by removing `ESEARCH RETURN (ALL)`.
- Thanks to [endolith](https://github.com/endolith) for fixing IPv6 host parsing in `add-imap`.
- Thanks to [Wes McKinney](https://github.com/wesm) for multiple Google OAuth app support and masked IMAP password entry.

---

## 0.10
<small>2026-03-15</small>

**New features**

- IMAP account support via `add-imap` command for syncing mail from any standard IMAP server.
- Remote TUI support: `msgvault tui` can connect to a remote server when `[remote]` is configured.
- `--account` flag on `search` to limit results to a specific account.

**Improvements**

- Auto-discover Apple Mail accounts during `import-emlx` by reading macOS `Accounts4.sqlite`.
- Shorten overly long MIME parse error messages to keep terminal output readable.

**Bug fixes**

- Fix Apple Mail V10 import to discover `.emlx` files in partition subdirectories.
- Prevent sync re-authentication from mixing tokens between accounts by adding `login_hint` and post-auth email validation.

**Acknowledgements**

- Thanks to [Ben Labaschin](https://github.com/EconoBen) for TUI remote-server support.
- Thanks to [David GG](https://github.com/davidggphy) for adding the `--account` search flag.
- Thanks to [Wes McKinney](https://github.com/wesm) for IMAP account support, Apple Mail V10 import fixes and account auto-discovery, MIME parse error truncation, and sync re-auth token isolation.

---

## 0.9
<small>2026-02-26</small>

**New features**

- `create-subset` command to generate smaller subset databases for testing or sharing.
- `remove-account` command to delete an account and all its local data.

**Improvements**

- Support modern Apple Mail V10 directory layouts during `import-emlx`.
- Handle expired or revoked OAuth tokens with automatic re-authentication and a `--force` flag.

**Bug fixes**

- Fix a foreign key constraint failure during message ingest.

**Acknowledgements**

- Thanks to [Hugh Brown](https://github.com/hughdbrown) for expired/revoked OAuth-token recovery with automatic re-authentication and `--force`.
- Thanks to [Hugh Brown](https://github.com/hughdbrown) for query-layer refactoring that reduced duplication between DuckDB and SQLite paths.
- Thanks to [Wes McKinney](https://github.com/wesm) for `create-subset`, `remove-account`, Apple Mail V10 layout support, and the ingest foreign-key fix.

---

## 0.8
<small>2026-02-24</small>

**New features**

- `import-mbox` command to import local MBOX archives.
- `import-emlx` command to import Apple Mail `.emlx` exports.
- MCP `stage_deletion` tool for Claude-assisted staged email cleanup.
- NAS/Docker deployment support with updated Compose templates.

**Improvements**

- Installation instructions for conda-forge and additional package managers.

**Bug fixes**

- Fix TUI label search and aggregate search behavior.

**Acknowledgements**

- Thanks to [Riccardo Iaconelli](https://github.com/ruphy) for the local mail import commands, `import-mbox` and `import-emlx`.
- Thanks to [Rob Elkin](https://github.com/robelkin) for the `stage_deletion` MCP tool.
- Thanks to [Ben Labaschin](https://github.com/EconoBen) for NAS and Docker deployment support.
- Thanks to [Pavel Zwerschke](https://github.com/pavelzw) for additional package-manager installation instructions.
- Thanks to [bchoor](https://github.com/bchoor) for store time-parsing unit tests.
- Thanks to [Wes McKinney](https://github.com/wesm) for TUI label and aggregate search fixes and Docker Compose template cleanup.

---

## 0.7
<small>2026-02-09</small>

**New features**

- HTTP API server with daemon mode and scheduled background syncs.
- Account filters for MCP `search`, `list`, and `aggregate` tools.
- Hide-deleted message filter with a revamped filter modal in the TUI.
- Gmail thread ID support in query results.
- Nix flake for reproducible builds.

**Improvements**

- Optimize incremental sync to reduce sync time.
- Harden cache validation and handling.

**Bug fixes**

- Fix CPU pinning behavior during batch deletion.
- Fix batch deletion terminal UI workflow issues.

**Acknowledgements**

- Thanks to [Ben Labaschin](https://github.com/EconoBen) for the HTTP API server, daemon mode, and scheduled sync foundation.
- Thanks to [Rob Elkin](https://github.com/robelkin) for account filters on MCP search, list, and aggregate tools.
- Thanks to [Ben Lovell](https://github.com/socksy) for the initial Nix flake and automated vendor-hash maintenance.
- Thanks to [Wes McKinney](https://github.com/wesm) for optimizing incremental sync, hardening cache handling, adding Gmail thread IDs to query results, improving batch-deletion UX, and adding the TUI hide-deleted filter.

---

## 0.6
<small>2026-02-05</small>

**New features**

- Secure file permissions with Windows DACL support.
- Windows update support with `.zip` archives and `.exe` binaries.
- `--home` CLI flag to set the base directory for archives.
- FTS5 full-text search index built and updated during sync, with automatic backfill for existing databases.

**Improvements**

- Strip surrounding quotes from CLI paths for Windows CMD compatibility.
- Suggest running `repair-encoding` when encoding errors are detected during sync.

**Bug fixes**

- Fix TUI search and navigation issues (pagination, scrolling, stats, zero-result handling).
- Fix silent error handling in encoding repair.
- Fix command-injection risk when launching OAuth browser.
- Fix Windows TOML parsing error hints for backslashes.
- Preserve cursor position when scrolling page up/down in the message list.
- Fix invalid UTF-8 handling during sync to prevent failures.

**Acknowledgements**

- Thanks to [Hugh Brown](https://github.com/hughdbrown) for cross-platform secure file permissions with Windows DACL support.
- Thanks to [Hugh Brown](https://github.com/hughdbrown) for several security and reliability fixes, including OAuth browser command-injection hardening, attachment path-traversal fixes, MCP bounds checks, panic handling, and encoding repair error handling.
- Thanks to [Wes McKinney](https://github.com/wesm) for FTS5 indexing and backfill, Windows update/build support, `--home`, Windows path diagnostics, invalid UTF-8 handling, and TUI search/navigation fixes.

---

## 0.5
<small>2026-02-04</small>

**New features**

- `export-attachment` and `export-attachments` CLI commands.
- Windows support with installer, config path fixes, and `--config` flag.
- MCP attachment support with embedded resources and `export_attachment` tool.
- Account management CLI with `add`, `list`, and `update` commands.

**Improvements**

- Improve Windows installer, remove `sqlite_scanner` dependency, and harden test reliability.

**Bug fixes**

- Fix cache consistency after deletions.
- Fix incremental export losing junction table data.
- Fix SQL injection vulnerability in query handling.
- Fix MIME date parsing issues.
- Fix path traversal risk in attachment export, including symlink traversal.
- Fix non-functional `sync-full` limit argument.
- Fix DuckDB type handling errors.
- Prevent crash when rethrowing panics during export.
- Add missing bounds checks in MCP handlers.

**Acknowledgements**

- Thanks to [Ethan Byrd](https://github.com/etbyrd) for account CLI updates and the `sync-full --limit` fix.
- Thanks to [Hugh Brown](https://github.com/hughdbrown) for security fixes across SQL query handling, attachment path traversal, symlink traversal, MIME date parsing, and panic handling.
- Thanks to [Rob Elkin](https://github.com/robelkin) for fixing cache consistency after deletions.
- Thanks to [Wes McKinney](https://github.com/wesm) for Windows installer/config support, attachment export commands, MCP attachment resources, `export_attachment`, DuckDB type fixes, MIME date fixes, and incremental export fixes.

---

## 0.4
<small>2026-02-03</small>

**New features**

- `--list` flag on `delete-staged` to preview staged deletions before executing.

**Improvements**

- Replace broken `--headless` device flow with clearer setup instructions.

---

## 0.3
<small>2026-02-02</small>

**New features**

- `sync` and `sync-full` run without arguments to sync all accounts.

**Improvements**

- Tighten private file permissions to `600` for better local data security.
- Improve deletion progress display and recovery behavior.

**Bug fixes**

- Fix deletion issues around scope escalation and checkpoint recovery.
- Fix missing `rows.Err()` handling when batching participants.

**Acknowledgements**

- Thanks to [Hugh Brown](https://github.com/hughdbrown) for tightening private-resource file permissions.
- Thanks to [Ethan Byrd](https://github.com/etbyrd) for fixing missing `rows.Err()` handling in participant batching.
- Thanks to [Matt Galligan](https://github.com/galligan) for fixing broken README documentation links.
- Thanks to [Wes McKinney](https://github.com/wesm) for making `sync` and `sync-full` run across all accounts, and for deletion workflow fixes around scope escalation, checkpoint recovery, and progress reporting.

---

## 0.2
<small>2026-02-02</small>

**Improvements**

- Use MCP server for chat instead of the built-in chat command.
- Reduce memory use during string joins for better performance.

**Acknowledgements**

- Thanks to [Hugh Brown](https://github.com/hughdbrown) for the memory-efficient string-join improvement.
- Thanks to [Wes McKinney](https://github.com/wesm) for replacing the built-in chat command with the MCP server.

---

## 0.1
<small>2026-02-02</small>

**New features**

- MCP server for AI-assisted email exploration.

**Improvements**

- Improve Linux compatibility by building against Ubuntu 20.04 (glibc 2.31).
- Rename `sync-incremental` command to `sync` for a simpler workflow.
- Show full version tag in the TUI title bar.
- Show helpful OAuth setup instructions when `client_secrets` is missing.

**Bug fixes**

- Fix TUI update notification to show commit and date info in release builds.
- Fix incorrect elapsed time reporting during sync.
- Fix recipient name filters to include BCC recipients.

**Acknowledgements**

- Thanks to [Ethan Byrd](https://github.com/etbyrd) for fixing recipient-name filters to include BCC recipients.
- Thanks to [Wes McKinney](https://github.com/wesm) for Linux build compatibility, the `sync` rename, OAuth setup guidance, TUI release/update polish, and sync elapsed-time fixes.

---

## 0.0
<small>2026-02-01</small>

Initial public release.

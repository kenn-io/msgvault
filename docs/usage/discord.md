---
last_edited: "2026-12-22"
title: Discord
description: Import personal Discord data packages or archive guild channels through a read-only bot.
---

Archive your Discord guild history into the same local database as your email
and other chat sources. Each guild is stored as its own `discord` source, and
each text channel, announcement channel, thread, or forum post becomes a
separate conversation. All Discord messages use `message_type = discord`.

Discord sync is read-only. It never sends or edits messages, reacts, changes
membership, or moderates a guild.

## Import a personal data package

You can import an extracted official
[Discord data package](https://support.discord.com/hc/en-us/articles/360004957991-Your-Discord-Data-Package)
without Discord credentials or network access:

```bash
msgvault import-discord-package /path/to/extracted-package
```

A package contains only the exporting account's **sent messages**, including
DMs. Messages from other people are not in it.

- **Directory layout.** The extracted directory must contain `account/user.json`
  and `messages/`, or `Account` and `Messages`. ZIP files aren't supported
  directly; extract the package first.
- **Daemon host.** Run the command on the daemon host; a remote client can't
  upload a package.
- **Transcript formats.** Legacy CSV transcripts are supported. JSON
  transcripts from current packages are experimental and have not yet been
  checked against a real export.
- **Separate source.** Each exporting account gets its own `discord_package`
  source, separate from bot guild sources even when both hold the same message.
- **Preserved fields.** Message and channel IDs, original text, timestamps, and
  channel metadata are kept. If a timestamp has no time zone, msgvault resolves
  it from the message ID.
- **Attachments.** Attachment URLs are stored as links, and media is not
  downloaded.
- **Size limit.** Packages with more than 100,000 channel folders are refused.

The command reports how many channels and messages it imported, updated, or
skipped, along with skip reasons, even if it stops partway through.

Re-running the import updates each message to the latest package without
creating duplicates, and keeps messages missing from a newer package.
If an import is interrupted, run the same command again. Pass `--no-default-identity`
if you don't want to assign this account to your default identity.

## Scope and prerequisites

Discord's bot API exposes guilds that the bot has joined, and does **not**
expose a person's direct-message history. msgvault doesn't accept user tokens
and doesn't implement a selfbot. Using a user token for automated access
violates Discord's rules.

To archive guilds, create a dedicated application and bot in the
[Discord Developer Portal](https://discord.com/developers/applications):

1. Create an application, add its bot user, and copy the bot token.
2. Enable **Message Content Intent** so message bodies are available.
3. Install the bot in each guild you want to archive with the `bot` scope and
   only **View Channels** and **Read Message History** permissions.
4. Explicitly grant the bot access to any private channels or threads you want
   to archive.

Don't grant Administrator, Send Messages, Manage Messages, or moderation
permissions. Private-thread coverage depends on what the bot can see. When you
run `add-discord`, it reports missing channel history, private-thread access,
and likely Message Content Intent problems without printing the token.

## Register guilds

Run `add-discord` and paste the bot token at the masked prompt:

```bash
msgvault add-discord
```

msgvault never accepts the token as a command-line flag. It stores the token in
an owner-only file under your msgvault token directory, separate from
`config.toml`.

Setup lists every guild visible to that bot. If the bot sees only one guild,
msgvault selects it automatically and prints its name and ID. If it sees more
than one, pick the guilds you want by repeating `--guild`:

```bash
msgvault add-discord \
  --guild 123456789012345678 \
  --guild 234567890123456789
```

`--guild` always overrides automatic selection. Each registered guild becomes
one source whose stable identifier is the guild ID; its mutable guild name is
only a display name.

### Multiple bot credentials

By default, a guild without a binding label uses the sole stored Discord bot
token. That works when you have one bot, and msgvault rejects a second unnamed
bot rather than silently changing the default.

When you need more than one bot, pass `--oauth-app` as a Discord credential
binding label:

```bash
msgvault add-discord --oauth-app archive-bot-a \
  --guild 123456789012345678
msgvault add-discord --oauth-app archive-bot-b \
  --guild 345678901234567890
```

msgvault resolves the label from protected Discord token records; you don't
need an `[oauth.apps]` entry. To promote an existing sole unnamed credential
before adding a second bot, rerun setup for that bot with `--oauth-app`, which
promotes its existing NULL-bound guild sources to the new label. If a binding
remains ambiguous, msgvault fails instead of guessing.

## Configure media, repairs, and channel filters

Discord settings in `config.toml` are optional. By default, msgvault downloads
attachments up to 50 MiB from channels with at most 20 members, and re-scans
the trailing seven days for edits, deletions, and changed reaction counts:

```toml
[discord]
max_media_bytes = 52428800
media_scope = "all"            # all, direct, or none
media_max_participants = 20    # skip media from larger channels; 0 = no cap
edit_rescan_window = "168h"

[discord.guilds."123456789012345678"]
include = ["456789012345678901"]
exclude = ["567890123456789012"]
# media = false                # per-guild media override
# max_media_mb = 25
```

Because most guild channels have more than 20 members, the default participant
cap keeps guild media out of the archive unless you raise the cap or set it to
`0`. Skipped attachments carry a typed `participant_threshold` marker rather
than a retry marker; see [Media policy](/docs/configuration/#media-policy).

`include` and `exclude` take Discord channel, thread, or forum-post IDs. An
empty `include` matches every accessible message container, and top-level
channels match their own IDs. Threads and forum posts inherit their parent's
state unless you list the child ID explicitly: a child in `exclude` overrides
an included parent, a child in `include` overrides an excluded parent, and
`exclude` wins if the same ID appears in both lists.

Use the exact guild ID from the source as the guild key. Never put tokens or
credential binding labels in this config block.

## Sync manually

Sync one registered guild by its ID or by an unambiguous display name:

```bash
msgvault sync-discord 123456789012345678
```

To sync every registered Discord source sequentially in stable source order,
omit the argument:

```bash
msgvault sync-discord
```

If one guild fails, later guilds still run, and the command exits non-zero with
an aggregate error. Interrupted runs resume from durable page checkpoints.

To set an exclusive lower bound, pass `--after` in `YYYY-MM-DD` or RFC3339
format:

```bash
msgvault sync-discord 123456789012345678 --after 2025-01-01
```

A bounded sync defers the full-source automatic repair of message text and
metadata, so rows older than the bound stay untouched. The next sync without
`--after` runs any repair still due. To repair historical rows without
contacting Discord, run `msgvault repair-derived --source-type discord`.

Pass `--full` to ignore normal completion cursors, re-fetch all available
history, repair existing rows, and detect historical upstream deletions:

```bash
msgvault sync-discord 123456789012345678 --full
msgvault sync-discord 123456789012345678 --full \
  --after 2025-01-01T00:00:00Z
```

Combined with `--after`, `--full` repairs only the bounded range and leaves
earlier archived rows untouched.

## Scheduled sync

After registering a guild, schedule it by its exact guild ID in a standard
`[[accounts]]` block:

```toml
[[accounts]]
email = "123456789012345678"
schedule = "*/30 * * * *"
enabled = true
```

Run `msgvault serve` to activate schedules. Because Discord display names are
neither stable nor unique, scheduled entries must use the guild ID. Each guild
is resolved and synced independently through the same importer as
`sync-discord`. Add a separate `[[accounts]]` block for each guild you want to
schedule.

## What gets archived

- Text and announcement channels, active and archived threads, and forum posts.
- Readable message text along with the complete Discord JSON payload. Channel
  and thread mentions [appear by name](#channel-mentions).
- Observed authors and mentions as participants; msgvault doesn't add the
  entire guild roster to every conversation.
- User-authored and bot-authored messages. Webhooks keep a stable webhook
  identity while preserving per-message username and avatar overrides.
- Known system events, such as joins, boosts, pins, and thread starters, as
  readable system text. Unknown future message types keep their raw JSON and a
  conservative rendering instead of being dropped.
- Reply links when their target exists. If a target was deleted, excluded by
  `--after`, or lives in another container, the referenced message and channel
  IDs stay in metadata, so the reply can appear as unavailable.
- Attachment metadata and, within your configured cap, content-addressed bytes.

### Channel mentions

Discord usually sends a channel mention as an ID, such as
`<#456789012345678901>`. msgvault archives it as the channel's name, such as
`#ops-alerts`, in message text, previews, and search. Mentions of archived
threads and forum posts use their titles. A mention stays as an ID when
msgvault has no name for it or when it appears inside code. Role mentions also
stay as IDs. The archived Discord JSON is unchanged.

After you upgrade, the first sync without `--after` rebuilds the text of
messages you already archived, once, so their mentions show names too. If
Discord's channel list can't be fetched, the rebuild waits for a later sync.

If you ran `msgvault repair-derived --source-type discord` before that first
sync, run it again afterward. The earlier repair couldn't name channels that
have no archived conversation, such as voice channels, because msgvault learns
those names during a sync.

When a channel is renamed, messages that a later sync fetches again take the new
name. Older messages keep the previous name until you run
`msgvault sync-discord <guild-id> --full`, or any sync followed by
`msgvault repair-derived --source-type discord`. Syncs with `--after` also save
channel names, so they work here too. If Discord sent the
channel's name with the message, msgvault always uses that name.

### Voice message metadata

Discord message metadata stores the complete nonzero message flag integer in
`messages.metadata.discord_message_flags`. When that value contains `8192`,
each attachment gets a `discord` object in `attachments.attachment_metadata`. A
nonempty waveform stays as the exact source string at
`attachments.attachment_metadata.discord.waveform`, even if it isn't valid
base64. An empty waveform still produces `{"discord":{}}`. Existing
`attachments.duration_ms`, MIME, and generic media type fields keep their
current meanings.

To inspect those fields, query the archive database directly with a SQLite or
PostgreSQL client. `msgvault query` reads the analytics cache, whose views
don't include every archive column used here.

For SQLite:

```sql
SELECT m.id AS message_id,
       json_extract(m.metadata, '$.discord_message_flags') AS message_flags,
       a.source_attachment_id,
       json_extract(a.attachment_metadata, '$.discord.waveform') AS waveform,
       a.duration_ms, a.mime_type, a.media_type
FROM messages AS m
JOIN attachments AS a ON a.message_id = m.id
WHERE m.message_type = 'discord'
  AND a.source_attachment_id LIKE 'discord:%';
```

For PostgreSQL, use the JSONB operators:

```sql
SELECT m.id AS message_id,
       m.metadata->>'discord_message_flags' AS message_flags,
       a.source_attachment_id,
       a.attachment_metadata->'discord'->>'waveform' AS waveform,
       a.duration_ms, a.mime_type, a.media_type
FROM messages AS m
JOIN attachments AS a ON a.message_id = m.id
WHERE m.message_type = 'discord'
  AND a.source_attachment_id LIKE 'discord:%';
```

On a fresh import or after a successful repair, NULL `attachment_metadata`
means the current mapper emitted no Discord voice metadata for that row. A row
imported before this change can also have NULL metadata because the old mapper
omitted the field, and missing or undecodable raw data can leave a historical
row unresolved. Therefore, NULL alone doesn't prove that a historical message
is non-voice. Before interpreting that value, run
`msgvault repair-derived --source-type discord` or inspect the archived
`discord_json`. Repair reads the archive and updates message text, previews,
search entries, and derived message and attachment metadata; it doesn't change
the archived JSON or download or rewrite media.

### Reactions

Reaction metadata is stored as stable summaries such as `👍 12`, including
custom emoji name, ID, animation state, and count. Version 1 doesn't fetch
reactor identities or populate normalized reaction rows, so reaction-detail
views and reaction analytics show no Discord reactions. The summaries stay in
stable message metadata for future provider-aware consumers, and the current
generic CLI and API message-detail models don't expose them.

## Edit and deletion consistency

New messages are collected incrementally. On each normal sync, every channel
and thread independently re-fetches its trailing `edit_rescan_window` of seven
days by default, refreshing edits, reaction-count changes, and upstream
deletions inside that window. For changes older than the window, run
`sync-discord --full`.

Deletion detection runs only after a complete, successful scan of the exact
container and time range. A partial page, cancellation, API failure, or lost
access never causes msgvault to infer deletions. Upstream-deleted messages are
marked deleted, while their archived content and attachments stay intact.

A `403` records `container_inaccessible_since`, and a Discord `404 Unknown
Channel` records `container_missing_since` along with its reason. Neither
response mass-deletes messages or discards the cursor, and a successful later
scan clears the marker. Messages deleted before msgvault first saw them can't
be recovered.

A channel that returns HTTP 400 or 5xx is counted as an error. Other channels
continue syncing, and the next sync retries the failed channel. Authentication
and rate-limit errors still stop the sync.

## Export a bounded history window

Use `export-messages` to export one registered guild from your archive without
contacting Discord:

```bash
msgvault export-messages \
  --start 2026-07-20T00:00:00Z \
  --end 2026-07-27T00:00:00Z \
  --message-type discord \
  --source discord:123456789012345678
```

The bounds form a half-open interval: `--start` is included and `--end` is
excluded, and both must be RFC3339 timestamps. The JSONL stream uses schema
`msgvault-message-export/1`. Discord channel types 10, 11, and 12 normalize to
`thread`, while other Discord containers normalize to `channel`. Parent
conversation IDs are kept when present.

Exported messages carry their archived full text and effective timestamp.
Source-deleted messages keep their content with `"deleted_from_source": true`,
while locally hidden duplicate rows are omitted. URLs stay inside message text
rather than moving to a separate provider-specific field.

The older `export-discord` command and `msgvault-discord-export/1` envelope
remain temporarily available for compatibility. New integrations should use
`export-messages`; the compatibility command is set to be removed after its
migration window closes.

Like `sync-discord`, both export commands route through the running local or
remote msgvault daemon. Export reads only the archive and never loads Discord
credentials or calls the Discord API.

## Attachment backfill and limits

To retry attachment downloads after a transient failure or after raising
`max_media_bytes` or `media_max_participants`, run `backfill-discord-media`:

```bash
# Scan all archived Discord messages that have attachments.
msgvault backfill-discord-media 123456789012345678

# Select only messages with incomplete attachment rows.
msgvault backfill-discord-media 123456789012345678 --only-incomplete

# Process every registered guild.
msgvault backfill-discord-media --only-incomplete
```

The default scan counts already-complete messages without downloading files or
re-fetching them from Discord. Backfill re-fetches only messages with pending
attachments to get fresh attachment URLs before retrying incomplete files.

Discord CDN URLs are signed and expire. A stored URL is provenance, not a
durable lazy-download link. If an over-cap or failed attachment matters to you, raise the cap before the initial history sync when possible. Once a
source message is deleted upstream, no API path remains to get a fresh signed
URL, and the metadata-only attachment is permanently unfetchable.

## Search, TUI, and API

Search and query Discord messages with the same commands as other sources:

```bash
msgvault search "release planning" --message-type discord
msgvault search "message_type:discord incident review"
msgvault query --format table "
  SELECT sent_at, from_name, subject, snippet
  FROM v_messages
  WHERE message_type = 'discord'
  ORDER BY sent_at DESC
  LIMIT 20
"
```

In the [TUI](/docs/usage/tui/), press `m` to switch to Texts mode, where
Discord channels and threads appear alongside other chat conversations. The
HTTP search and message endpoints use the same `message_type = discord` filter;
see [Web Server](/docs/api-server/). If vector search is enabled, run
`msgvault embeddings build` after a manual sync, or enable
`[vector.embed.schedule].run_after_sync` for scheduled syncs.

## Remove a guild

Remove one guild source and its archived rows by passing its stable guild ID:

```bash
msgvault remove-account 123456789012345678 --type discord
```

Removing a guild doesn't modify Discord. If another registered guild shares the
bot token, msgvault keeps the token and deletes it only after the last
referencing guild source is removed. A credential is also kept if removal is
forced during an active sync, and content-addressed attachment files referenced
by another source are kept as well.

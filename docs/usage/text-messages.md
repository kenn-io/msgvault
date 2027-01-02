---
last_edited: "2026-12-25"
title: Text Messages
description: Import chats and texts from common exports, and browse synchronized Teams and Discord conversations in msgvault.
---

You can search old texts and chats alongside your email. Import a local export
using one of the commands below, or connect [Beeper](/docs/usage/beeper/),
[Slack](/docs/usage/slack/), [Microsoft Teams](/docs/usage/teams/), or
[Discord](/docs/usage/discord/) for ongoing sync.

In the [Web UI](/docs/web-ui/), chats appear grouped into conversations under
**Messages**; open a conversation to read its messages. In the
[TUI](/docs/usage/tui/), press `m` to switch to Texts mode.

| Local source | What to provide |
|---|---|
| [WhatsApp](#import-whatsapp) | Android `msgstore.db`, or `msgstore.db.crypt15` with its 64-digit key; Apple `ChatStorage.sqlite`, or unpacked per-chat TXT |
| [Signal](#import-signal) | Signal Android backup decrypted by signalbackup-tools |
| [Signal readable export](#import-signal-export) | Native version-1 directory (`metadata.json`, `main.jsonl`, optional `files/`) |
| [iMessage](#import-imessage) | macOS `chat.db` |
| [iMazing Messages](#import-imazing-csv) | CSV export root, `csv/` directory, or chat folder |
| [Google Voice](#import-gvoice) | Google Takeout Voice directory |
| [Google Chat Takeout](#import-google-chat) | Extracted Takeout parts; explicit owner email |
| [Reddit](#import-reddit) | Extracted account-data CSV export |
| [Telegram](#import-telegram) | Telegram Desktop Machine-readable JSON export |
| [LINE](#import-line) | `Line.sqlite` from an unencrypted iPhone backup |
| [X DMs](#import-x) | Extracted X account archive |
| [Instagram](#import-instagram) | Extracted account JSON download |
| [IRC](#import-weechat) | WeeChat logger directory |
| [Facebook Messenger](#import-messenger) | Download Your Information export |
| [SMS Backup & Restore](#import-synctech-sms) | XML backup |
| [Slackdump](/docs/usage/slack/#import-a-slackdump-export) | Export directory or ZIP |

## import-whatsapp

Use `import-whatsapp` to import direct and group chats from an Android
`msgstore.db` or an Apple `ChatStorage.sqlite` database. msgvault detects the
database format automatically. For an encrypted `msgstore.db.crypt15`, see
[Encrypted Android backups](#encrypted-android-backups).

```bash
msgvault import-whatsapp <database> --phone <your-number>
```

You must pass `--phone` in E.164 format (for example, `+447700900000`).

### Flags

| Flag | Required | Description |
|---|---|---|
| `--phone` | Yes | Your phone number in E.164 format (must start with `+`) |
| `--contacts` | No | Path to contacts `.vcf` file for name resolution |
| `--key-file` | Encrypted backup | File containing the 64-digit key for a `msgstore.db.crypt15` backup |
| `--media-dir` | No | Android Media folder or unpacked TXT export media directory; Apple database imports do not download media files |
| `--limit` | No | Limit number of messages (for testing) |
| `--display-name` | No | Display name for the phone owner |
| `--no-default-identity` | No | Do not auto-confirm the phone number as this source's "me" identity |

### Examples

```bash
# Basic import with required phone number
msgvault import-whatsapp ~/whatsapp/msgstore.db --phone +14155551234

# With contacts file for name resolution
msgvault import-whatsapp msgstore.db --phone +14155551234 \
  --contacts contacts.vcf

# With contacts and media
msgvault import-whatsapp msgstore.db --phone +14155551234 \
  --contacts contacts.vcf --media-dir ./Media
```

### Encrypted Android backups

You can import `msgstore.db.crypt15` directly if you protected the backup with
a 64-digit encryption key. crypt12, crypt14, password, and passkey backups are
not supported.

1. In WhatsApp, open **Settings → Chats → Chat backup → End-to-end encrypted
   backup**. If WhatsApp offers a passkey, tap **More options**, then choose the
   64-digit key.
2. Save the key in a text file, such as `key.txt`, before you tap **Create**.
   Spaces and line breaks between the digits are fine. WhatsApp cannot recover
   a lost key.
3. In **Chat backup**, tap **Back up** and wait for it to finish.
4. Copy `msgstore.db.crypt15` from the phone to your computer. It is usually in
   `Android/media/com.whatsapp/WhatsApp/Databases` on the phone's internal
   storage.
5. Import the backup:

```bash
msgvault import-whatsapp msgstore.db.crypt15 --key-file key.txt \
  --phone +447700900000
```

If the backup already uses a password or passkey, turn off end-to-end encrypted
backup, turn it on again with a 64-digit key, and make a new backup. The new key
does not open older backups. See
[WhatsApp's encrypted backup help](https://faq.whatsapp.com/490592613091019/?cms_platform=android)
for the current steps.

The import gives the same result as importing the decrypted `msgstore.db`, and
the other Android options work the same way. If the key is wrong, the encrypted
database is damaged, or the header is unreadable, the command reports an error
and adds nothing to your archive.

Leave enough space in the msgvault data directory for the full decrypted
database, which is larger than the backup. msgvault removes this copy on success
or failure. If the process stops before cleanup, delete the leftover
`msgvault-whatsapp-*` directory there, or in the system temporary directory or
`~/.msgvault/tmp` if msgvault could not use the data directory. msgvault does
not delete your key file.

### Per-chat TXT exports

Import one unpacked WhatsApp TXT export with explicit parsing assumptions:

```bash
msgvault import-whatsapp ./chat.txt --format text --phone +12025550123 \
  --chat-id garden-club --chat-type group --chat-title "Garden club" \
  --me "Mira" --date-order dmy --timezone America/Vancouver \
  --media-dir ./chat-media
```

Use the same `--phone`, `--chat-id`, `--chat-type`, `--date-order`,
`--timezone`, and `--me` values on later exports of the same chat. Changing
saved assumptions fails; use a new `--chat-id` for an export with a different
date order or timezone.

- **Direction and senders.** Pass `--me <sender label>` to mark messages whose
  sender matches that label as outgoing (`is_from_me`) under your `--phone`
  participant. Other sender names are stored as chat-scoped labels, and
  recognized English, Spanish, and German system notices stay senderless.
- **Renamed contacts.** Every export after a contact rename must include at
  least two distinct earlier messages that uniquely identify that sender.
  Otherwise, the new name is archived as a separate sender, and later exports
  may duplicate that person's history. An export with fewer than two such
  messages can also re-add messages first imported after the rename. Search by
  the original name or number to find a matched sender.
- **Supported headers and bounds.** Supports numeric Android `date, time -
  payload` and iOS `[date, time] payload` headers, with or without the comma
  after the date, and multiline bodies. One export must use the comma on every
  header or on none. Without it, a later line that starts with a date and time
  also fails if its date separator differs from line 1's. Unrecognized lines
  that start with a date, numeric clock, and header separator fail preflight
  before opening the archive; dated prose and clocks stay in the preceding
  message body. Inputs are bounded to 128 MiB, 250,000 records, and 1 MiB per
  record.
- **Media.** WhatsApp's `<attached: NAME>` and whole-line
  `NAME (file attached)` markers resolve inside `--media-dir` (regular files up
  to 100 MiB, rejecting path traversal and symlinks outside the directory).
  `<attached: NAME>` must start the line or follow the invisible U+200E mark
  after an iPhone document's name and page count. Only the edited-message note
  may come after it.
  Missing files can be supplied on a later import of the same TXT; once
  archived, the first stored file is kept. If that archived file is later lost,
  importing again restores it from an identical copy in `--media-dir`, or counts
  it as missing. `<Media omitted>` and marked English iPhone `… omitted`
  placeholders count omitted media.

### Apple WhatsApp on macOS

Point `import-whatsapp` at the native WhatsApp database or a copy of it:

```bash
msgvault import-whatsapp --phone +447700900000 \
  "$HOME/Library/Group Containers/group.net.whatsapp.WhatsApp.shared/ChatStorage.sqlite"
```

Reading the native store may require Full Disk Access for your terminal in
**System Settings → Privacy & Security**.

To keep your archive current with the daemon, add a scheduled
[`[[whatsapp_apple]]` entry](/docs/configuration/#apple-whatsapp-sources) and
run `msgvault serve`. Make sure to grant Full Disk Access to the process
running the daemon as well. The first run reads the whole store, and later runs
pick up changed messages.

To pick up new messages manually, run the same command again. Each run writes
only messages that are new or changed, including edited text, a sender or chat
that `LID.sqlite` now resolves to a phone number, or a message that moved to
another chat. Because `--limit` counts only those writes, unchanged messages do
not use it up. If a run is interrupted, run the command again to finish.
Messages you delete in WhatsApp stay in your archive.

A rerun reads only the chats that changed since the last successful import.
WhatsApp's database tracks a revision counter on every message and group member
row, and msgvault compares each chat's name, message count, row IDs, and
revision totals against what it recorded last time. msgvault reads every chat
again when `LID.sqlite`, the profile push names, the phone number, or the
database itself (its Core Data store ID) changes, when any other import of the
same source ran in between (even one that failed), or when the database lacks
those counters or that ID. To compare every message regardless, for example
after restoring an older WhatsApp backup or editing archived messages by other
means, pass `--full`.

Apple imports link text and URL replies to quoted messages in the same source.
If the quoted message is in another chat and only becomes available in a later
run, use `--full` to revisit the reply's chat and fill in the link.

The first import of a large database can take several minutes. To pull in
recent messages first, pass `--after` (`YYYY-MM-DD` in local time; `--before`
also works), then run the command again without date flags:

```bash
msgvault import-whatsapp --phone +447700900000 --after 2026-01-01 \
  "$HOME/Library/Group Containers/group.net.whatsapp.WhatsApp.shared/ChatStorage.sqlite"
```

`--after` includes that day and `--before` excludes it, and `--after` must be
earlier than `--before`. A dated run imports only messages inside that window
and never removes messages already in your archive, so the later full run adds
the rest. It still creates every chat, so chats with no messages in the window
appear empty until you run the full import. Android `msgstore.db` imports
reject `--after` and `--before`.

### Format limits

| Format | Imported today | Not included |
| --- | --- | --- |
| Android `msgstore.db` or `msgstore.db.crypt15` | Chats, messages, media captions, voice message transcripts, business templates and interactive button text, contact cards, shared locations, participants, reactions, reply links, stars, attachment metadata (including when files are missing), and available media from `--media-dir` | crypt12, crypt14, password, and passkey backups; skipped row types listed below |
| Apple `ChatStorage.sqlite` | Text, URL, and captioned image, video, document, and GIF messages (recording missing-file attachment metadata) from direct and group chats, reply links to archived quotes, sender attribution, and available contact, participant, and push names | Uncaptioned media messages, voice notes, stickers, media file downloads, system notices, calls, and reactions |

**Skipped Android message types.** Android imports skip non-message and
unsupported row types and count them as skipped: system notices (type 7),
missed calls and calls (types 10 and 90), statuses/stories (type 11), deleted
messages (types 15 and 64), disappearing-message timer changes (types 36 and
56), polls (type 66), albums (type 99), advanced chat privacy notices (type
112), and hidden protocol rows (types 87 and 116). Any remaining imported
message without text or attachment metadata is reported as an empty message in
the summary.

**Skipped Apple message types.** Apple `ChatStorage.sqlite` imports archive
text (type 0), URLs (type 7), and captioned images, videos, documents, and GIFs
(types 1, 2, 8, and 11). Uncaptioned media messages, voice notes (type 3), and
stickers (type 15) are skipped and reported separately in the summary, along
with system notices, calls, deleted rows, contact cards, and locations.

When you use `--contacts` for name matching, vCard phone numbers must include a
country code. msgvault does not guess a country for local numbers.
For Mexican numbers with or without a 1 after +52, and Brazilian mobile
numbers with or without the 9 after the area code, WhatsApp and your contact
card can use different spellings. A single card can list either spelling or
both. Separate cards for the two spellings stop msgvault from linking them,
but a link or name from an earlier import stays (the link until you unlink
it). When both spellings already belong to separate saved people, msgvault
does not link them, and a chat whose spelling your card does not list stays
unnamed. Rerun `import-whatsapp --contacts` with your vCard after importing
iMessage, Signal, or other sources to link their entries to earlier WhatsApp
chats.

Apple imports can also fall back to the sender names stored by WhatsApp when
no stronger name is available. Exports without the optional group-participant
table can still be imported.

Pass your own phone number with `--phone` for either format. msgvault records
it as the source's confirmed "me" identity unless you pass
`--no-default-identity`. This confirmation also happens after a completed run
that reports recoverable message errors.

## import-signal

Import direct and group chats from a Signal Android backup. Signal encrypts
its backup files, so first unpack one with
[signalbackup-tools](https://github.com/bepaald/signalbackup-tools), using the
30-digit passphrase Signal showed when you turned on chat backups:

```bash
signalbackup-tools signal-2026-01-01-00-00-00.backup <passphrase> --output ~/signal-backup/
msgvault import-signal ~/signal-backup --phone +14155551234
```

The trailing slash selects directory output. The output directory holds `database.sqlite`, `DatabaseVersion.sbf`, and one
`Attachment_*.bin` file per attachment. Keep `DatabaseVersion.sbf` beside the
database so msgvault can check its version. Pass the directory or the
`database.sqlite` file. Export without `--onlydb`, which also omits the required
version file. Missing or oversize attachments
and files that cannot be stored are skipped and counted; their messages still
import. Long text stored in an attachment needs its file to import the full text; without it, only the inline preview is
available on a first import.

### Flags

| Flag | Required | Description |
|---|---|---|
| `--phone` | Yes | Your Signal phone number in E.164 format (must start with `+`) |
| `--trust-phone` | No | Accept `--phone` when the backup does not record its own account's number |
| `--attachments-dir` | No | Directory holding the `Attachment_*.bin` files (default: the database's directory) |
| `--display-name` | No | Display name for the phone owner |
| `--limit` | No | Maximum new messages to import (0 imports all; must be non-negative) |
| `--no-default-identity` | No | Do not auto-confirm the phone number as this source's "me" identity |

msgvault identifies the backup's own account from its messages. It refuses the
backup when no messages identify that account, when it has a different number
than `--phone`, or when the backup does not record that account's number. A
folder backup (Signal's newer local backup format) converted by
signalbackup-tools leaves that number out: pass `--trust-phone` to import it
under `--phone`.

### What is imported

- **Chats:** direct chats and groups, with group titles and current members.
- **Messages:** text with `@` mentions spelled out, sender, and sent and received
  times. Long text stored in an attachment is imported in full and indexed for search.
- **Edits:** an edited message keeps one archive entry with its newest text and
  is marked as edited. A short replacement takes precedence over an older long-text attachment.
- **Replies:** a reply links to the message it quotes when that message is in
  the archive.
- **Reactions:** emoji reactions with who reacted.
- **Attachments:** files from the backup directory, with captions added to the
  message text. Stickers are marked as stickers.
- **Contact cards:** the name, organization, phone numbers, and email addresses
  on a shared card, added to the message text.

Contacts whose number Signal knows are matched by number, so they join the same
person as their WhatsApp or SMS messages. Contacts Signal knows only by their
account ID are recorded. If a later backup adds
a phone number, their archived messages and group membership follow that contact.

### Run it again

Run the command with each newer backup. A rerun adds
new messages and updates existing edits and reactions. It reuses archived
attachments and stores newly available files. For messages still present in
Signal, each rerun replaces the archived reactions with the ones in the backup
and clears any text removed by an edit.

Missing, oversized, or failed attachment files leave message text available and count as missing or skipped attachments. File storage failures also count as errors. Reruns store files that become available later.
If the import fails or is interrupted, rerun it to finish.
The message summary separates new messages from those already archived, including unchanged messages.
The unresolved reply count covers messages written in that run.

If a backup marks an archived message as deleted for everyone, msgvault marks
it as deleted from Signal and keeps its earlier archived text, attachments,
reactions, and reply links. Re-importing an older backup keeps the deletion
mark and the latest archived revision (including text and removed link
previews) so older backups do not restore deleted or superseded content.
msgvault never marks a message as deleted just because it is missing from a backup.
Use `msgvault deletion mark --ids <id> --undo` if you need to clear a manual
deletion mark on a Signal message.

### Format limits

msgvault reads Signal Android database versions 185 through 331. It refuses
newer versions before writing to the archive. It reads the version from
`DatabaseVersion.sbf`; a missing or invalid version file stops the import. Older
versions and databases missing required tables or columns also stop with an error.

These are left out:

- SMS and MMS that Signal stored as the phone's SMS app, and calls. Import those
  from an SMS backup with [`import-synctech-sms`](#import-synctech-sms).
- Group and safety-number updates, timer changes, payments, and other events.
- Messages deleted for everyone that were never archived.
- Stories and group story replies, scheduled messages that were not sent yet,
  and earlier versions of edited messages.
- MMS groups, story distribution lists, and call links.
- Signal Desktop and iOS databases.

## import-imessage

Use `import-imessage` to import messages from the local iMessage database on
macOS:

```bash
msgvault import-imessage
```

By default, the command reads from `~/Library/Messages/chat.db`. You do not
need any positional arguments.

To keep Messages current with the daemon, enable a schedule under
[`[imessage]`](/docs/configuration/#imessage), grant Full Disk Access to the
process running the daemon, and run `msgvault serve`. The first scheduled run
each day reads all of `chat.db`; later runs read new messages. Manual imports
always read all messages unless you set a filter. Failed messages and
attachments are retried on the next scheduled run; attachments recorded as
unavailable are checked again during the next daily full read. Pick an interval
that leaves enough time for a full read. **Sources** shows
the run history and offers **Sync now**.

!!! warning
    **Full Disk Access required.** macOS protects `~/Library/Messages/chat.db`, and the msgvault background service reads it. The service has your terminal's access only if that terminal started it. Grant Full Disk Access to your terminal app in **System Settings > Privacy & Security > Full Disk Access**, then run `msgvault daemon restart` from that terminal before importing, with the same `--home`, `--config`, or `MSGVAULT_HOME` as the import if you use one. If launchd or another supervisor runs the service, grant access to that service and restart it through the supervisor instead.

This import is read-only and does not modify your iMessage database. New imports
store tapbacks as reactions on their target messages. Tapbacks on different parts
of a message share one reaction per sender. Date and message limits apply to
tapback events selected by the import; later bounded imports retain reactions
from events already applied.

Tapbacks whose target is missing from the source or archive are reported as
dropped tapbacks. A resumed import does not retry them after advancing its
cursor; a later full read can retry them if the source target is available.

Inline replies link to the first message of their thread if it is archived and
still in `chat.db` at that import. Links already set stay if Messages later
deletes that message. A full read also links replies archived earlier.

msgvault copies eligible attachments referenced by `chat.db` into the archive
from the `Attachments` and `StickerCache` folders under `~/Library/Messages`.
Full reads revisit those files, so changed files are archived again, and
bytes already archived stay in place if a file can no longer be read. If you
are importing a copied `chat.db`, pass `--messages-root` to point at the copied
Messages folder and rebase paths from a Mac home folder onto it. msgvault keeps
attachment metadata when a file is unavailable or exceeds the default 250 MiB
file limit or 20-participant conversation limit. The import summary counts
unavailable and skipped attachments (including paths outside those folders), so
an import without Full Disk Access on the `Attachments` folder does not look
clean. iMessage voice notes are `.caf` files. They stay in the archive but are
not transcribed, because Docbank only accepts the audio formats listed in
[Send audio to Docbank](/docs/usage/beeper/#send-audio-to-docbank).

To record attachment metadata without copying files, pass `--no-attachments`.
When you pass `--no-attachments`, msgvault skips the size and participant
limits and records metadata only. You can configure the participant and size
limits under `[imessage]` in `config.toml`, or override the file size for one
run with `--max-media-mb`; see [Configuration](/docs/configuration/#imessage).
Skipped attachments keep their metadata and the reason they were skipped. If
you rerun with a stricter limit, msgvault keeps bytes already archived for
files that have not changed.

msgvault stores Apple timestamp sentinels and dates outside years 1 through
9999 as missing dates, while keeping those messages and their raw timestamp
evidence (including empty sync placeholders). Undated messages are excluded
from dated analytics.

To fix dates imported by an older version of msgvault, rerun `import-imessage`
against the same database without `--after`, `--before`, or `--limit`, keeping
your original `--db-path` and `--me` options if you used them. The import
updates existing messages without creating duplicates. When it clears a
previously stored date, msgvault rebuilds analytics so the old date is removed
there too.

RCS messages get the type `rcs` and the label `RCS`; if an older version of
msgvault imported them as iMessage, the next full read corrects both.

Each full read updates archived messages to match `chat.db`.
msgvault marks edited messages and removes any parts the sender unsent.
The first import to see a newly unsent part also erases that message's saved
earlier versions; later edits keep history as usual.
Edited text replaces the archived text. When a message no longer has text in
`chat.db` (such as when someone unsends a message on iOS 16, macOS 13, or
later), the next full read clears its archived text and snippet, and keyword
search no longer matches that text. The message itself stays in the archive
with its date and participants. Messages deleted from `chat.db` also stay in
the archive.

If msgvault cannot decode a message's text or verify the current wording after
an edit, it keeps any archived text and counts the message under
`Unreadable text` in the import summary.
Each unreadable message counts as one run error. Sources lists up to 10 unreadable messages, and each run reports them until
their text can be read.

An iMessage source stays bound to one `chat.db` database because archived
messages are keyed by `chat.db` row ID. Before writing, `import-imessage` checks
that incoming row IDs match the archived message GUIDs and that the database
matches the source's saved identity. If `chat.db` was rebuilt or belongs to a
different Mac or backup, the import stops with an error and leaves the archive
unchanged. Point `--db-path` (or `db_path` under `[imessage]`) back to the
original `chat.db` to resume importing into that source.

### Flags

| Flag | Default | Description |
|---|---|---|
| `--db-path` | `~/Library/Messages/chat.db` | Path to chat.db |
| `--before` | — | Only messages before this date (YYYY-MM-DD) |
| `--after` | — | Only messages after this date (YYYY-MM-DD) |
| `--limit` | `0` | Limit number of messages (for testing) |
| `--me` | — | Your phone/email for recipient tracking |
| `--contacts` | — | Path to a `.vcf` file used to backfill participant display names |
| `--messages-root` | `~/Library/Messages` | Messages folder to read attachments from; rebase copied Mac paths here |
| `--no-attachments` | `false` | Do not copy attachment files (attachment metadata is still recorded) |
| `--max-media-mb` | `0` | Skip files larger than this many MiB; `0` uses `max_media_mb` from `[imessage]` (default 250) |

### Examples

```bash
# Import all iMessages (auto-discovers chat.db)
msgvault import-imessage

# Import only recent messages
msgvault import-imessage --after 2024-01-01

# Use a custom database path (e.g., from a backup)
msgvault import-imessage --db-path /Volumes/Backup/Messages/chat.db

# Set your identity for recipient tracking
msgvault import-imessage --me +14155551234

# Backfill display names from a Contacts.app vCard export
msgvault import-imessage --contacts ~/contacts.vcf
```

`--contacts` accepts a vCard file such as macOS Contacts.app's
**File > Export > Export vCard** output. msgvault matches display names by
phone number or email address and only fills in participant names that are
currently empty.

## import-imazing-csv

Use `import-imazing-csv` when you no longer have the original Apple Messages
database, but you still have an iMazing CSV export:

```bash
msgvault import-imazing-csv ~/Downloads/messages-export \
  --me +14155550100 --timezone America/Los_Angeles
```

You can pass an export root or a folder of CSV files:

```text
messages-export/                 messages-export/
├── csv/                         ├── conversation-a.csv
│   └── conversation-a.csv       └── conversation-b.csv
└── attachments/
    └── photo.jpg
```

You can also pass a chat folder, where iMazing puts the attachments beside the
CSV file:

```text
Alice/
├── messages.csv
└── 2024-06-01 12 00 00 - Alice - IMG_0001.jpg
```

msgvault does not scan subfolders for CSV files, so import each chat folder
separately. The importer accepts comma, tab, or semicolon delimiters. Each
message CSV must include `Chat Session`, `Message Date`, `Service`, and `Type`
columns. msgvault also imports any other standard iMazing columns present. If a
CSV file lacks the required columns, the import stops with an error unless its
filename matches a message attachment under the same rules as other files
beside the CSV.

A CSV file that has the required columns is imported as a chat. If a message in
another CSV file names it as an attachment, it can be a chat export that someone
sent, so the import stops before it saves any messages. Move the file to the
`attachments/` path in the error message to import it as an attachment.

If you pass the export root or its `csv/` folder, msgvault looks in the
export's `attachments/` folder first, then beside the CSV files. If you pass
a chat folder directly, msgvault looks beside the CSV files first, then in
the `attachments/` folder next to the chat folder.

A file beside the CSV matches a message in two ways:

- **Dated name.** The filename follows iMazing's pattern from the example above:
  the message's date and time (with colons replaced by spaces), a chat label,
  and the attachment name, separated by ` - `. iMazing may convert the file
  (such as HEIC to JPG) or shorten the name. msgvault checks for the
  original attachment name before converted or shortened ones. If the folder's
  CSV files hold more than one chat, or if the chat label contains ` - `, the
  label must match `Chat Session`. Otherwise any label matches, because iMazing
  can use a label that differs from `Chat Session`.
- **Exact name.** The filename matches the `Attachment` column value exactly.

msgvault prefers a unique dated match over an exact-name match. If one dated
file matches more than one message, or multiple dated files match one message,
msgvault does not use those dated files. If msgvault cannot identify the file
for an attachment, it records the attachment as missing rather than guessing
and storing the wrong photo. Messages can still share a file whose name matches
their `Attachment` column exactly.

The importer identifies group chats from observed senders. A title like
`A & B & C` can supply extra member names only after messages identify at least
two other senders, and a title alone does not create participants.

### Flags

| Flag | Default | Description |
|---|---|---|
| `--me` | (required) | Your phone number or email address; determines outgoing identity |
| `--timezone` | local IANA zone (required on Windows) | Timezone used for dates without an explicit offset |
| `--contacts` | — | vCard file used to fill empty participant names by phone or email |
| `--no-default-identity` | `false` | Do not auto-confirm the `--me` value as this source's "me" identity |

Pass `--timezone` if the export came from a different timezone or your local
zone cannot be resolved. When you omit `--timezone`, msgvault resolves the
local IANA zone on Unix hosts; Windows has no dependable local IANA zone, so
the flag is required there. msgvault stores the chosen IANA name with the
source, and any later import for the same `--me` value must use the same zone
to keep offset-free dates stable across machines and daylight-saving
transitions.

### What happens on re-import

Matched messages keep their IDs. If the `Text` cell is empty or contains
only whitespace, msgvault keeps the archived text. A valid `Edited Date`
marks a message as edited, as does replacing existing text with different
nonblank text. The mark stays even if a later export omits the date.

msgvault keeps `Deleted Date` in the raw row. It never infers that a message
was unsent or deleted from that date, a blank cell, or a missing row.

If several messages share the same chat, send time, direction, sender, and
service, msgvault uses the other exported fields to tell them apart. When
it cannot match a changed row to one of them, it adds a new message and
leaves the archived messages intact.

Re-imports reuse existing attachment occurrences. msgvault copies
referenced files under `attachments/` or beside the CSV into its content-addressed store
up to 100 MiB per file, and records larger files as skipped. Missing files and
filenames that match several files are reported as missing and can be resolved
on a later rerun. None of those outcomes stop the import or contact enrichment
from finishing. If a previously stored source file disappears, its archived
bytes remain available; if its bytes change, msgvault updates the same
attachment occurrence with the new content.

msgvault always keeps the raw `Replying to` value. It creates a reply link only
when that value contains exact body, sender, and rendered-date evidence for one
earlier message in the same conversation. Ambiguous replies stay unlinked.

!!! note
    iMazing CSV rows do not share IDs with Apple's `chat.db`. Rerunning the same CSV is deterministic, but importing overlapping history through both `import-imazing-csv` and `import-imessage` can create duplicates.

    `Chat Session` titles identify conversations within one imported source. Identical titles share a conversation. Renaming a title on a later export creates another conversation and can duplicate its messages.

## import-gvoice

Use `import-gvoice` to import texts, calls, and voicemails from a Google Voice
Takeout export:

```bash
msgvault import-gvoice <takeout-voice-dir>
```

Pass the `Voice` folder from a [Google Takeout](https://takeout.google.com)
export. It should contain a `Calls/` subdirectory and a `Phones.vcf` file.

!!! note
    Only text messages appear in TUI text mode. Call logs and voicemails are stored, though they are not currently browsable in the TUI.

When you extract the Takeout export, keep the voicemail recordings beside their
HTML files. msgvault archives each available recording as an attachment to its
voicemail so you can export it with the standard
[attachment export commands](exporting.md#export-all-attachments-from-a-message).

If a voicemail has no usable audio reference or its recording cannot be stored,
msgvault still adds an attachment record marked `failed` with reason
`fetch_failure` and zero stored bytes. A named recording keeps its source
filename. Because of this, attachment queries can distinguish missing audio
from a voicemail with an archived recording.

### Flags

| Flag | Default | Description |
|---|---|---|
| `--before` | — | Only messages before this date (YYYY-MM-DD) |
| `--after` | — | Only messages after this date (YYYY-MM-DD) |
| `--limit` | `0` | Limit number of messages (for testing) |
| `--no-default-identity` | `false` | Do not auto-confirm the phone number as this source's "me" identity |

### Examples

```bash
# Import from Google Takeout Voice directory
msgvault import-gvoice ~/Downloads/Takeout/Voice

# Import only messages from a date range
msgvault import-gvoice ~/Downloads/Takeout/Voice \
  --after 2020-01-01 --before 2024-01-01
```

### Get your Google Voice data

1. Go to [Google Takeout](https://takeout.google.com).
2. Deselect all products, then select only **Google Voice**.
3. Export and download the archive.
4. Extract the ZIP file, then pass the `Voice` folder inside `Takeout` to `msgvault import-gvoice`.

## import instagram

Import retained Instagram chats, message requests, and available media from an
extracted account JSON download. This personal export import is separate
from [professional account comment sync](instagram-comments.md) and
[Meta inbox sync](meta-messages.md).

```bash
msgvault import instagram --account orbit.example --self-name "Nova Example" ./export
```

Only `<thread>/message_<N>.json` files in `inbox` and `message_requests` under
`your_instagram_activity/messages` are supported. HTML, ZIP files, and other
layouts are not imported. The summary reports sent records, skipped records,
unsupported files, failed message files (with their export-relative paths and
reasons), and missing or rejected media. Deleted, unsent, encrypted, and
unexported history cannot be recovered.

`--account` and `--self-name` are required. Handles are lowercased with any
leading `@` removed so refreshed downloads for the same account share one
source (`instagram_export`). `--self-name` marks sent messages on an exact
decoded display-name match, and the importer automatically confirms the account
owner's default identity for the source unless you pass `--no-default-identity`.

Senders of unaccepted `message_requests` threads get a per-thread synthetic
address so a stranger using a friend's display name is not merged into that
friend's contact. Once a request is accepted and appears in `inbox`, its
messages promote to the standard inbox contact.

Instagram names every deleted account "Instagram User", so each chat with one
gets its own person. Import the same export again to separate deleted accounts
that an earlier import mixed together. Two deleted accounts in one group still
count as one person.

Each run rereads the export using content-derived message keys, adding new
messages and retrying missing media without deleting archived messages or
stored media. `--limit N` caps new messages per run (`0` imports all; negatives
are rejected).

## import-messenger

Use `import-messenger` to import Facebook Messenger conversations from a
Download Your Information export:

```bash
msgvault import-messenger --me <you@facebook.messenger> <dyi-export-dir>
```

You must pass `--me` using msgvault's synthetic Messenger identifier format,
for example `test.user@facebook.messenger`. msgvault uses it as the source
identifier and to mark which messages are yours.

Messenger DYI exports can contain JSON, HTML, or both. By default,
`--format auto` imports JSON when it is present because JSON preserves
millisecond timestamps and richer reaction data. To force a specific format,
pass `--format html`, `--format json`, or `--format both`.

### Flags

| Flag | Default | Description |
|---|---|---|
| `--me` | (required) | Your synthetic Messenger identifier, e.g. `test.user@facebook.messenger` |
| `--format` | `auto` | Export format to import: `auto`, `json`, `html`, or `both` |
| `--limit` | `0` | Limit number of messages (for testing) |
| `--no-resume` | `false` | Start fresh instead of resuming an interrupted import |
| `--checkpoint-interval` | `200` | Save progress every N messages |
| `--no-default-identity` | `false` | Do not auto-confirm the `--me` value as this source's "me" identity |

### Examples

```bash
# Import a Facebook DYI export
msgvault import-messenger --me test.user@facebook.messenger ~/Downloads/facebook-export

# Import both JSON and HTML copies when you deliberately want both
msgvault import-messenger --me test.user@facebook.messenger --format both ./dyi
```

!!! note
    Facebook DYI exports do not contain stable participant IDs. msgvault synthesizes participant identifiers from names as `<slug>@facebook.messenger`, and treats identical slugs as the same participant. Message requests and filtered messages are the exception: anybody can write one under any name, so their senders stay separate contacts.

## import-synctech-sms

Use `import-synctech-sms` to import XML or ZIP backups created by
**SMS Backup & Restore** by SyncTech Pty Ltd:

```bash
msgvault import-synctech-sms <path> --owner-phone <your-number>
```

You must pass `--owner-phone` in E.164 format. The importer can bring in SMS,
MMS, call logs, and MMS attachments from local XML or ZIP backup files.

An MMS among three or more people, including you, is archived as a group chat.
If a received MMS does not say who sent it, msgvault shows no sender.

For local and Google Drive backups, msgvault skips individual MMS attachments over 25 MiB and continues importing the messages and smaller files.
The conversation shows the file as **Not archived**, and **Sources** lists affected messages by date and phone number when available.
If an earlier import stopped at a large attachment, import the backup again to pick up the messages it missed.

A damaged record does not stop an import. msgvault replaces characters that XML does not allow with `�`, leaves out dates after the year 9999, and keeps a message whose attachment data is damaged without that file.
A text without a phone number, such as an unfinished draft, is archived in a chat with only you.

If msgvault cannot read one of several backup files, it imports the others and then reports the failed file. A Google Drive source tries that file again on every sync, and each of these syncs fails until you replace the file or remove it from the folder.

If the backup lists your own number in national form, such as `07700900000` for
`+447700900000`, msgvault counts it as another person. A one-to-one picture
message can then show as a group chat.

### Flags

| Flag | Default | Description |
|---|---|---|
| `--owner-phone` | (required) | Your phone number in E.164 format |
| `--sms` | `true` | Import SMS records |
| `--mms` | `true` | Import MMS records |
| `--calls` | `true` | Import call logs |
| `--attachments` | `true` | Import MMS attachments |
| `--no-default-identity` | `false` | Do not auto-confirm the phone number as this source's "me" identity |

### Examples

```bash
# Import one local backup file
msgvault import-synctech-sms sms-backup.xml --owner-phone +14155551234

# Import a ZIP backup but skip call logs
msgvault import-synctech-sms sms-backup.zip --owner-phone +14155551234 --calls=false
```

!!! warning
    Encrypted SMS Backup & Restore backups are not supported. Turn off encryption in the Android app and export again before importing.

## SyncTech Google Drive sources

If **SMS Backup & Restore** uploads backups to Google Drive, configure a source
once and let `msgvault serve` import them on a schedule:

```bash
msgvault add-synctech-sms-drive phone-backups \
  --owner-phone +14155551234 \
  --folder-id <drive-folder-id> \
  --google-account you@gmail.com

msgvault sync-synctech-sms phone-backups
```

`add-synctech-sms-drive` adds a `[[synctech_sms.sources]]` entry to
`config.toml`. Drive imports skip files they already imported, wait for files
to settle before reading them, and stage downloads under the msgvault data
directory while the import runs.

| Flag | Default | Description |
|---|---|---|
| `--owner-phone` | (required) | Your phone number in E.164 format |
| `--folder-id` | (required) | Google Drive folder ID containing backup files |
| `--google-account` | (required) | Google account used for Drive access |
| `--schedule` | `30 4 * * *` | Cron schedule used by `msgvault serve` |
| `--oauth-app` | — | Named Google OAuth app to use |

## Browse texts

To search email, chats, calendar events, and meeting notes together, start
`msgvault serve` and open the [Web UI](/docs/web-ui/). Chat results stay
grouped as conversations so short message fragments do not crowd **Messages**.
Open any conversation to read its matching messages in context.

To browse from the terminal, launch the TUI and press `m` to cycle from Email
to Texts mode:

```bash
msgvault tui
```

Texts mode shows your conversations list, and you can select a conversation to
read its messages. Pressing `m` again moves to Meetings, then People when it is
available, and then back to Email.

Texts mode is only available once you have imported text data. See the
[TUI documentation](/docs/usage/tui/) for keyboard shortcuts and navigation.

## Deduplication

You can safely run any importer on this page multiple times. Rerunning the same
source import does not create duplicates within that source. Different formats
that do not share source IDs, such as an iMazing CSV and `chat.db` (or Facebook
Messenger JSON and HTML exports), can still overlap, and importing a wider
Messenger export into an archive created by an older version can also create
duplicate messages.

## Resumable imports

Large importers save checkpoints where the source format supports them. Other
importers, including iMazing CSV, are deterministic. If a run is interrupted,
run the same command again to update existing rows in place.

## After you import

Most chat import and sync commands rebuild the analytics cache automatically.
If a newly imported or synced source does not show up in aggregate views right
away, run `msgvault build-cache`. Your imported texts, Teams messages, and
Discord conversations are then available in the Web UI and TUI.

```bash
# Launch the TUI and press 'm' for text mode
msgvault tui

# View updated archive stats
msgvault stats
```

## import-telegram

In Telegram Desktop, export your data as **Machine-readable JSON**, choose the
media you want to keep, and import the directory containing `result.json`:

```bash
msgvault import-telegram /path/to/TelegramExport
```

Full exports identify your account automatically. For a single-chat export,
pass your numeric Telegram user ID with `--me`:

```bash
msgvault import-telegram --me 482111 /path/to/chat-export
```

Imported messages include senders, replies, reactions (`recent` actors),
checklists, invoices, edit markers, and available media. The importer skips
service messages, unsupported entries (including rich messages and giveaways),
and polls, locations, or contacts that have no text or media, and counts
missing media in the import summary.

A later export adds new messages, fills in missing media, and stores media
added by a current message edit while preserving already-archived bytes. For
messages marked as edited, msgvault updates the archived text and search
results. Older edits — and unedited exports replayed over an archived edit —
are ignored so obsolete text or files cannot overwrite a newer revision.
Original senders, sent times, stored media, and messages missing from the
export stay in the archive.

Messages archived before msgvault supported Telegram edits have no stored
edit time. Start with your newest export. The first time an export marks
one of these messages as edited, msgvault saves its JSON and counts it as
updated even if the text is unchanged. An older export can overwrite newer
text on that first import. Re-import the newer export to restore it.

Replies link once their parent arrives in a later export. Telegram export users
link to Beeper users who share the same numeric Telegram user ID. For Beeper
users already in your archive, the link appears when a sync revisits their chat
(`sync-beeper --full` covers quiet chats).

To download new messages from your account without an export, use
[Telegram sync](telegram.md). If you also sync Telegram through Beeper,
[choose which copy of each chat to search](searching.md#search-one-copy-of-overlapping-chats).

Every exported chat becomes a conversation, even if it has no messages. On
each import, msgvault updates the conversation title with the export's chat
name when that name is non-empty.

If an import is interrupted, rerunning it resumes after the last completed chat
as long as `result.json` is in the same directory and its contents have not changed.
Pass `--no-resume` to scan every chat again, or `--limit N`
to cap how many messages one run adds.

## import-reddit

Import an extracted Reddit account-data export to search Chat,
legacy private messages, and your own posts and comments:

```bash
msgvault import-reddit /path/to/reddit-export
msgvault import-reddit --me fictional_owner /path/to/reddit-export
msgvault search lantern --message-type reddit_pm
```

The importer reads your handle from `statistics.csv` (`account name`). Pass
`--me` if that value is missing; a `--me` handle that disagrees with
`statistics.csv` stops the run before writing to the archive. Handles are
case insensitive, accept a `u/` or `/u/` prefix, and must use ASCII letters,
digits, underscores, or hyphens after removing that prefix. Pass
`--no-default-identity` to skip default identity creation.

The importer reads top-level regular `chat_history.csv`, `messages.csv`,
`messages_archive.csv`, `posts.csv`, and `comments.csv`, plus numbered splits
(`_N.csv`), in filename order. Extract ZIP archives first. Empty and
header-only CSV files are valid, and unsupported top-level files are listed in
the summary. Essential columns are `message_id` and `message` for Chat, and
`id` for private messages, posts, and comments. Missing essential columns,
empty or duplicate headers, invalid UTF-8, quoting errors, and CSV records
over 8 MiB (including line breaks inside quoted fields) stop the run and name
the failing file. Rows completed before an error stay archived, and later files
are not read. Malformed `statistics.csv` rows stop preflight before any writes
and report the file and record number.

Re-run the same directory after an interruption or after fixing a bad file.
Already archived records keep their original text and dates, new records are
added, and missing rows never delete archived messages. Chat (`reddit_chat`)
and legacy private messages (`reddit_pm`) join chat discovery using the generic
`chat` conversation type without guessing whether a thread is direct or group.
Chat rows with a `channel_url` group together under `channel_name`; rows
without one stay isolated. Posts (`reddit_post`) and comments (`reddit_comment`)
stay outside chat analytics and Texts mode, appear as Archive items in the Web
UI's Explore view, and normalize subreddit titles to `r/<subreddit>`. Original
CSV columns (including IP addresses, filenames, and record numbers) stay in raw
message evidence, and unknown dates or senders remain unknown.

Permalinks (expanded to `https://www.reddit.com/...` when relative), post URLs,
and comment media URLs are appended to the message body for display and search.
The per-file summary counts each eligible comment row with a nonblank `media`
cell as a missing media reference, without downloading remote files. Undated
records appear in live search, message details, and SQL browsing, while
date-based cache views omit them; set
[`[analytics].engine = "sql"`](../configuration.md#analytics) for live
browsing. Coverage reflects only what Reddit included in the export, and format
support is based on the
[fixture provenance](https://github.com/kenn-io/msgvault/tree/main/internal/reddit/testdata/export)
rather than a real user export.

## import-line

LINE keeps its iPhone history in a Core Data store, `Line.sqlite`, that an unencrypted iPhone backup includes. Make the backup with Finder (macOS), the Apple Devices app (Windows), or `idevicebackup2` with encryption turned off, then point the import at the backup directory, the one that holds `Manifest.db`:

```bash
msgvault import-line "$HOME/Library/Application Support/MobileSync/Backup/<device>"
```

macOS protects the backup folder. Grant Full Disk Access to the process running the msgvault daemon, which reads the backup, in **System Settings → Privacy & Security**.

The command also accepts the LINE `Messages` directory copied out of a backup, or its `Line.sqlite` file. `UnifiedGroup.sqlite` beside the store supplies group names and member lists; without it, groups have no title and list only the members that `Line.sqlite` records. Group snapshots add observed members and retain members seen in earlier imports. A `Line.sqlite-wal` file beside the store is read with it, so messages the phone had not yet folded into the main file are included. The backup files themselves are never modified. A backup that holds stores for more than one LINE account (one `PrivateStore` directory per account that was ever signed in on the phone) is refused. Use a backup browser to extract the `Messages` directory for the account you want, including its SQLite files and write-ahead logs, then import the extracted directory.

Direct chats, groups, and rooms become conversations. Text messages are archived with their senders and reply links; rich messages from official accounts keep their readable text. The owner of the account is read from the store's Keep Memo chat. When the store has none, pass your LINE user ID:

```bash
msgvault import-line --me u0123456789abcdef0123456789abcdef ./Messages
```

Photos, videos, files, stickers, calls, and system notices such as joins and unsent messages are counted in the import summary and skipped: the phone's store holds no media bytes, and the other kinds carry no text. Sends that never completed have no message id and are skipped too.

A later backup adds the messages the archive lacks and leaves archived messages unchanged. Messages are keyed by chat and LINE message id. An interrupted import resumes after the last completed chat when `Line.sqlite` has the same path and the message store, group store, and their write-ahead logs have the same contents. A change to any of those files restarts the scan. Use `--no-resume` to scan every chat again, `--limit N` to cap the messages added in one run, or `--no-default-identity` to skip auto-confirming your LINE user ID as the source's "me" identity.

Encrypted backups are not supported; decrypt or re-make the backup without a password first. LINE for Mac and LINE for Windows keep their own stores and are not read.

## import google-chat

Tested evidence covers redacted public 2024 personal-account
exports with English, UTC-suffixed dates: a two-person DM, Space records, thread
IDs and exact attachment filenames. Export provenance is inferred from producer
fingerprints; the publishers edited their samples. The Space folder name and
combined root layout are inferred. Current exports, other locales/time zones,
non-Human senders, larger group DMs, edit/deletion markers, Workspace and
externally owned spaces remain unverified. Multipart handling has synthetic tests.

Extract each supplied archive part locally, then pass all part directories and
your exporting account's email:

```bash
msgvault import google-chat --me owner@example.com /path/to/part-001 /path/to/part-002
```

You can point the command at a directory containing `Takeout/Google Chat`,
`Google Chat`, or `Groups`, or at a `Groups` directory itself. Extract any
compressed files first, and run the command on the daemon host; a remote client
cannot upload local exports. msgvault reads DM and Space folders that contain
`messages.json`, along with optional `group_info.json` and
`Users/User …/user_info.json` files. If a supplied owner profile disagrees with
`--me`, msgvault refuses the import. When no profile is present, ownership
evidence remains unavailable and `--me` selects the archive source.

As msgvault reads your export, it validates owner profiles and keeps provider
message IDs, folder conversation IDs, topic IDs, original date strings, and full
message records, including unknown fields. English UTC dates become timestamps,
while other dates stay unknown and are counted. Messages with unknown dates
remain archived and searchable, though timestamp-based analytical-cache lists
and analytics exclude them. msgvault does not infer reply links from topic IDs
or identify people by display name. In a verified two-person DM, msgvault treats
the other person as the recipient of messages you send and records you as the
recipient of messages they send. Group membership alone doesn't establish who
received a message, while sender and body search remain available.

msgvault indexes all supplied parts before importing, with limits of 64 MiB per
JSON file and 250 MiB per attachment. It matches media across parts by exact
conversation-relative `export_name` paths, rejects path traversal and escaped
symlinks, and keeps empty files. Missing media, invalid media paths, and
oversized attachments are counted, while oversized JSON files, ambiguous media,
and storage errors stop the run. If an export filename is truncated or stale,
msgvault reports it as missing and never guesses. To repair a missing media
slot, independently verify which local file belongs to that reference, restore
its referenced `export_name` within the conversation directory, and replay the
import.

In a later export, Takeout can give the same attachment a different
`export_name` and assign its old name to another message's file. When that
happens, replay follows the original message's `original_name` in the later
export. If either export omits that name or repeats it within the message, the
attachment stays missing.

The import summary reports counts for supplied conversations and messages,
additions, duplicates, unsupported records, unknown senders, unparsed dates,
unsupported roster members, stored and missing media, and memberships with no
supplied messages. Those counts cover only the supplied files. Conflicting
individual message IDs are counted as unsupported and skipped; the first
committed snapshot stays unchanged, and later records continue. Invalid
containers, ambiguous files, resource limits, storage failures, and unsupported
stored raw formats stop the run, though earlier committed messages remain
available.

After an interruption or missing-media extraction, re-run the command with all
parts. Replay adds missing messages and fills missing media slots, leaving
previously stored text, metadata, and bytes as first imported. Membership is
additive, and absence from a later export never deletes archived history. To
skip assigning the source as your default identity, pass
`--no-default-identity`.

msgvault imports emoji reactions along with the people who added them, saves
them in the archive, and shows them with the message. Importing a newer export
adds new reactions to already archived messages without removing existing ones.
Custom workspace emoji are not imported as reactions.

Takeout covers retained exported history, with no lifetime-history guarantee.
[Google's export help](https://support.google.com/chat/answer/10126829?hl=en)
says personal Chat exports exclude group messages and spaces created by work or
school accounts. Work/school users should contact their administrator;
organization exports exclude groups and spaces created outside the domain.
A membership without supplied messages does not prove that history is available.

## import-x

Use `import-x` to import direct and group DMs from an extracted
[X account archive](https://help.x.com/en/managing-your-account/how-to-download-your-x-archive):

```bash
msgvault import-x /path/to/x-archive
msgvault import-x --me 100001 /path/to/x-archive/data
```

Point the command at the archive root or its `data` directory. `account.js`
supplies your numeric owner ID; if it is missing, you must pass
`--me <numeric-id>`, and msgvault rejects an override that conflicts with
`account.js`. Numeric X IDs stay separate from public usernames. Missing names,
timestamps, and recipients remain unknown, and malformed timestamps also stay
unknown while their original strings remain in message evidence.

The importer reads `direct-messages.js`, `direct-messages-group.js`, and their
`-partN.js` files with matching `window.YTD.direct_messages.partN` or
`window.YTD.direct_messages_group.partN` assignments. It reads each
`dmConversation`'s `conversationId` followed by its `messages` array and
imports `messageCreate` records. Redacted real records cover direct and group
messages, a group `joinConversation.participantsSnapshot`, and a direct-media
URL, while numbered parts, account metadata, and media bytes have synthetic
test coverage. HTML-only exports, ZIP files, and newer encrypted-chat formats
are not supported. What gets imported depends on the archive's contents, and
deleted or lifetime history is not guaranteed.

Imported messages appear in Texts and in search. Each message keeps its
original JSON, timestamp string, and source filename as evidence, though this
preserves imported message evidence rather than a complete backup of the
original export. Messages without usable dates stay in the archive and live
full-text search, while date-based cache views may omit them. Group membership
snapshots add observed participants without removing earlier observations or
inferring per-message recipients. One encountered snapshot and its provenance
stay in conversation metadata, though it does not establish the final roster.
The importer skips service and membership events as messages and counts them in
the summary, with invalid records and unknown events counted separately.

Named group chats use the most recent name recorded in the archive as their
title. If you imported a group before msgvault read these names, run `import-x`
again on the same archive to add its title. Importing an older archive later
can bring back an earlier name.

Local media comes from `direct_messages_media` or
`direct_messages_group_media`. The archive viewer names each file
`<messageCreate.id>-<URL filename>` in the corresponding directory, including
video URLs. Video naming has synthetic test coverage against the viewer code,
and no real video record is included in the fixtures. msgvault never fetches
URLs. Nonregular, missing, empty, unsafe, or oversized files remain missing
attachments, and the existing 250 MiB chat attachment limit applies. Each JSON
event is capped at 1 MiB, while whole conversations stream with no
conversation-size limit.

Rerunning the import skips archived messages, retries attachment slots that
still lack bytes, and keeps first-imported text, raw evidence, and stored
media. You can replay an interrupted import safely, and absent data never
deletes archived data. The summary reports direct and group
conversation entries (which can repeat across numbered parts), added and
duplicate messages, skipped events, invalid records, and media outcomes. To
skip recording the source account as a default identity, pass
`--no-default-identity`.

## import weechat

Use `import weechat` to import IRC channels and private messages from the logs
that [WeeChat](https://weechat.org/)'s logger plugin writes:

```bash
msgvault import weechat ~/.local/share/weechat/logs --me alex
msgvault import weechat ./logs --me alex --me alex_ --timezone Europe/Berlin
```

Point the command at the directory that holds the
`irc.<network>.<buffer>.weechatlog` files. The importer reads WeeChat's default
log format, where each line is a timestamp, a prefix, and the message,
separated by tabs. It reads both default time layouts, even in one log: UTC,
the default since WeeChat 4.8 (`2025-12-06 10:00:01.123456Z`), and local time,
the default before it (`2025-12-06 10:00:01`). An upgraded WeeChat keeps
writing local time until you run `/reset logger.file.time_format`. Logs in subdirectories, rotated or compressed logs, and logs
with a customized time format or customized join, quit, network, error, or
action prefixes are not read. Logs of other plugins and IRC server buffers are
ignored. A network whose name holds dots, such as `irc.example.org`, is told
from its buffers by its server buffer's log, `irc.server.irc.example.org.weechatlog`,
so keep that log in the directory.

Each network becomes its own account, each channel or private-message buffer a
conversation, and each chat line or `/me` action one message. An action keeps
WeeChat's form, `* nick does something`. Joins, parts, quits, nick, mode and
topic changes, notices, and errors are counted in the summary and not
imported. A line without a timestamp continues the message before it. Nicks
are identified per network without their case or channel-status prefix (`@`,
`+`, and so on), so the same nick on two networks stays two participants.

IRC logs do not say which nick is yours. Pass `--me` once for every nick you
have used, one nick per `--me`; messages from those nicks are marked as sent by you on every
imported network. If nick ownership differs across networks, import each
network's logs from a separate directory. Naming another nick on a later run also marks its messages
that are already archived. You are a member of every imported conversation;
where none of your named nicks spoke, the first `--me` nick stands for you.
Members are set again on every run, so they follow a change to `--me`. In a
private chat, your lines are addressed to the other person and theirs to the
nick you last used there.

`--timezone` names the zone WeeChat ran in. It applies only to local log times;
UTC times ignore it. On Unix, msgvault uses the local zone when you omit it; on
Windows it is always required. A local time that occurs twice
when clocks go back is read as its first occurrence.

You can import a growing log directory again and again: each run adds only
the lines the archive lacks, and identical lines with the same timestamp all
stay. A last line WeeChat is still writing waits for the next run. So does
the last message of a log changed in the last three minutes, since WeeChat
may still add lines to it; pass `--settled` when the logs are copies or
WeeChat has stopped. Archived messages keep the text, sender, and time of their first import,
including when you later pass a different `--timezone`.

If v0.28.0 imported a log that mixes both time layouts, run
`msgvault remove-account <network> --type weechat` and import again; this
deletes that network's archived messages, so do it only if your logs still hold
the full history.

## import signal-export

Import a native Signal readable export
directory containing `metadata.json` (version 1), `main.jsonl`, and optional
`files/` media:

```bash
msgvault import signal-export /path/to/signal-export --phone "+447700900000"
```

Pass `--phone` in E.164 format. Contacts resolve using Signal's `signal_aci`
and `signal_pni` identifiers plus phone matching (`EnsureParticipantByPhone`),
matching `import signal`. Re-running with a newer export adds new messages and
repairs missing attachment slots while preserving each message's first archived
snapshot. Pass `--no-default-identity` to skip confirming `--phone` as this
source's "me" identity.

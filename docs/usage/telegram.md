---
last_edited: "2026-12-21"
title: Telegram
description: Sync messages and media from your own Telegram account.
---

Sync messages and media from your own Telegram account into the archive, without
an export and without a bridge. msgvault signs in as a separate session and
downloads new messages when you run `sync-telegram` or on a daemon schedule.

Synced messages use `message_type = telegram`, the same type as
[Telegram export imports](text-messages.md#import-telegram), under a separate
source of type `telegram_sync`. The session has full access to your account,
but msgvault only reads: it never sends messages, never marks chats as read,
and never joins or leaves chats.

## Before you start

1. Open <https://my.telegram.org>, sign in, and go to **API development
   tools**.
2. Create an application. Any title and short name work.
3. Keep the **App api_id** (a number) and the **App api_hash** (a secret).

One `api_id` and `api_hash` pair works for all of your Telegram accounts.

## Add a Telegram account

```bash
msgvault add-telegram --api-id 123456
```

1. Type the API hash at the hidden prompt. You can also pipe it on stdin or
   set `MSGVAULT_TELEGRAM_API_HASH`. If the account has a cloud password, do
   not use stdin: msgvault then cannot ask for the password.
2. On a device where Telegram is signed in, open **Settings > Devices > Link
   Desktop Device** and scan the QR code. You can also open the
   `tg://login` link printed under the code on that device.
3. If the account has a cloud password (Two-Step Verification), type it at
   the hidden prompt.

The code is valid for about 30 seconds. If you do not scan it in time, the
command stops; run it again.

The new session shows in **Settings > Devices** as **msgvault**.
msgvault keeps it in an owner-only file under `tokens/`. The cloud password is
used once and is never stored.

Each Telegram account becomes its own source, so you can add several. Signing
in again with the same account replaces its session and logs out the old one.

After you sign in, turn off **New Secret Chats** and **Incoming Calls** for
the msgvault session in **Settings > Devices**. The session cannot use them.

## Choose chats

By default, `sync-telegram` downloads every chat except broadcast channels.
To choose chats, list them:

```bash
msgvault list-telegram-chats
```

Copy the values of the `KEY` column to `config.toml`:

```toml
[telegram]
chats = ["user123456", "chat789012"]
```

You can also choose chats in the Web UI, in **Settings > Sources > Telegram**.
Select **All chats except selected** to skip some chats, or **Only selected
chats** to sync only the chats that you select. The list shows the chats that msgvault already archived. To add the other
chats of your accounts, click **Refresh chat list**: only then does msgvault
ask Telegram. While a sync uses an account, the refresh cannot list its
chats; try again when the sync ends.

When `chats` is empty, msgvault selects every chat, except that broadcast
channels (`TYPE` `channel`) sync only with `channels = true`. A broadcast
channel listed in `chats` syncs regardless of `channels`, while `exclude_chats`
skips matching chats and wins over `chats`. A supergroup has a `channel` key but
`TYPE` `group`, and it syncs like other groups. When a basic group (`chat<id>`)
is upgraded to a supergroup (`channel<id>`), msgvault follows the migration so
your `chats` or `exclude_chats` choice for the old key still applies to the new
supergroup.

If a key in `chats` or `exclude_chats` matches no dialog, sync fails before
archiving messages and names the missing key. With several Telegram accounts,
sync [only warns](../configuration.md#filters-that-match-nothing). See
[`[telegram]`](../configuration.md#telegram).

## Sync messages

```bash
# First sync: only messages after a date.
msgvault sync-telegram --after 2026-11-01

# Later syncs: only messages newer than the last stored one.
msgvault sync-telegram
```

The first sync of a chat reads its whole history, or only the messages after
`--after`. A long history can take a long time, so start with `--after`.
Later syncs continue from the last stored message of each chat.

- **Interrupted runs.** The next run continues without duplicates.
- **`--limit N`.** The sync stops after N new messages per account.
- **Long waits.** If Telegram asks to wait more than five minutes, the sync
  stops and keeps its place. msgvault saves the wait, up to 24 hours. Until
  it ends, syncs and chat lists for that account do not contact Telegram,
  and a sync records a paused run.
- **Interrupted first sync.** Run it again with the same `--after`. Without
  it, chats that the first run did not reach download their whole history.
- **Chats without access.** A chat that you left or were removed from is
  skipped and reported.
- **Other Telegram errors.** The other chats still sync, and the command
  reports the failure.
- **Attachment storage errors** (such as a full disk). The account's sync
  stops, and the next sync downloads the files that are still missing.

## Media

Not in the latest release yet.

Media download is off by default. Set `media = true` to turn it on. Then
each sync downloads the photos, files, videos, voice and video notes, audio,
stickers, and GIFs of new messages. A shared contact is stored as a vCard.
Video thumbnails, locations, polls, link previews, and stories are not
downloaded.

If a sync stops while it downloads media (rate limit, Ctrl-C, or the daemon
pauses it for other work), the next sync resumes unfinished downloads if
media is still on and the files haven't changed. Resuming with `--no-media`
or `media = false` marks unfinished downloads as skipped. Later syncs don't
retry failed or skipped downloads, including media from messages archived
before you turned media on.

View-once and self-destructing media is never downloaded.

```toml
[telegram]
media = true      # default false: media is marked skipped
max_media_mb = 8  # larger files are skipped; same default as Telegram export
```

- **`--no-media`.** This run does not download media.
- **Errors.** A failed download is marked failed and the sync continues. The
  run counts it as an error in Sources.
- **Large groups.** There is no participant limit: media of every synced chat
  is downloaded. Use `exclude_chats` or `media = false` to limit it.

**Settings > Sources > Attachments > Telegram** in the Web UI edits the same keys.

## Sync on a schedule

Do the first sync by hand with `--after`, then let `msgvault serve` sync on a
schedule:

```toml
[telegram]
enabled = true
schedule = "*/30 * * * *"
```

You can also set these keys in **Settings > Sources > Telegram** in the Web
UI. Restart a running daemon after you change
`[telegram]`. Each run syncs every Telegram account, one after the other,
with the same chat selection as
`sync-telegram`. A scheduled run has no `--after` or `--limit`: a chat with no
stored messages downloads its whole history. If Telegram asks an account to
wait more than five minutes, that account pauses until the wait ends; the
other accounts still sync.

**Sync now** on the Sources page in the Web UI starts the same run at once.

## What is archived

- Text (including formatted rich-message blocks), sender, outgoing status (including posts made as an anonymous admin or as your own channel), time, replies, forwards, and the edited flag.
- Link targets next to their text, as in exports.
- The username of each person and of public groups and channels. When a
  person changes the username, the old one stays as history. Exports do not
  include usernames, so importing an export records none.

Service messages (joins, calls, pins) are skipped. [Media](#media) is
stored as attachments. Captions are stored as text; media messages without a caption
appear with empty text and count toward `--limit`. Reactions, later edits, and
deletions are not synced. Forum topics are stored as one conversation, as in
exports. Secret chats are not available to any API client.

## Telegram exports and sync

An export import and a sync are separate sources, so a message in both
appears twice. Put both sources in one [collection](multi-account.md#collections) to
search them together. Both use the same Telegram user IDs, so people from an
export, a sync, and Beeper link to the same person.

## Remove an account

```bash
msgvault remove-account user123456 --type telegram_sync
```

`remove-account` logs the session out on Telegram first, so it leaves
**Settings > Devices**, and then deletes the archived data. If the logout
fails, nothing is removed and you can run the command again. Use `--type`
because an export import of the same account has the same identifier.

## Risks

- Telegram can limit or ban accounts that use unofficial clients too much.
  msgvault sends at most one request per second and only reads.
- The session has full access to the account until it is logged out. Keep
  `tokens/` private, and remove the session in **Settings > Devices** if you
  stop using msgvault.

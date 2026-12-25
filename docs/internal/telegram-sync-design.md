# Native Telegram Sync

Design for regular, incremental Telegram sync from the user's own account.

## Summary

Telegram reaches the archive today in two ways. `import-telegram` reads a
Telegram Desktop JSON export, and Beeper bridges Telegram through its own
service. An export is a large manual snapshot and does not suit regular sync.
Beeper adds a third party and an account that many users do not have.

msgvault will read Telegram history directly over MTProto with a user session,
in the same shape as Matrix:

```text
msgvault add-telegram --api-id <id> [--no-default-identity]
msgvault list-telegram-chats [account]
msgvault sync-telegram [--account user<id>] [--after <date>] [--limit N]
```

The first sync of a chat reads its history from `--after`, or all of it. Later
runs read only messages newer than the per-chat cursor. The daemon runs the
same sync on a cron schedule when the user turns it on. `remove-account` logs
the session out before it deletes the source.

The client is `gotd/td`, a pure-Go MTProto implementation, so the build stays
free of CGO and of a Python or TDLib sidecar.

User documentation: [Telegram](../usage/telegram.md), the
[CLI reference](../cli-reference.md#add-telegram), and
[`[telegram]`](../configuration.md#telegram).

## Goals

- Archive new Telegram messages on a schedule without a manual export and
  without a bridge.
- Store rows with the same fields and identities as `import-telegram`.
- Resume an interrupted run from a durable checkpoint without duplicates in the
  sync source.
- Never write to the Telegram account: no sent messages, read receipts,
  joins, or deletions.
- Keep the account's ban risk as low as an unofficial client can.
- Nothing runs after merge until the user adds an account or sets a schedule.

## Non-goals

- Reactions. `import-telegram` does not store them either.
- Edits and deletions after a message is archived. The archive keeps each
  message as it was downloaded, as `import-telegram` does. Re-reading history
  costs requests and FLOOD_WAIT.
- Forum topics as separate conversations. A forum stays one conversation, as
  in the export.
- Secret chats. The API does not return them.
- Merging the export and the sync into one source.
- Takeout sessions (`account.initTakeoutSession`). See decision 6.
- Turning off New Secret Chats and Incoming Calls for the session, for now.
  See decision 8.

## Login and removal

Login runs in the CLI process, not in the daemon, because the daemon
subprocess has no terminal for the cloud password prompt. The CLI hands the
new session to the daemon through the `clirun` environment allowlist
(`MSGVAULT_TELEGRAM_LOGIN`); the daemon saves the token file and creates the
source. `add-inline` splits its work between the two processes in the same way.

The account is known only after the QR code is scanned, so `add-telegram`
cannot ask before it replaces a session. A different account adds a new
source. The same account replaces its session, and the old session is logged
out, as `add-matrix` replaces a device.

`remove-account --type telegram_sync` calls `auth.logOut` before it deletes the
token file and the source. If the logout fails, the source stays. This is the
order `remove-account` uses for a Matrix device.

## Storage

- **Token file.** `tokens/telegram_<sha256(user_id)[:12]>.json`, mode 0600, as
  the Matrix token file. It holds `version`, `user_id`, `api_id`, `api_hash`,
  and the gotd `session`. Replacing an existing session stages the new login in
  `tokens/pending_telegram_<sha256(user_id)[:12]>.json` before logging out the
  old session.
- **Lock.** One `gofrs/flock` file per account,
  `tokens/.telegram_<sha256(user_id)[:12]>.lock`, for login, chat listing,
  sync, and removal. It is never deleted: a second process could lock a new
  file while the first holds the old one.
- **Cursor.** Versioned JSON in the `sync_runs` checkpoint (`sync_type =
  "telegram_sync"`): `{"version": 1, "peers": {"<peer key>": <id>}}`.
  `access_hash` is not stored; the dialog list returns a fresh `InputPeer`.
- **Rows.** `source_message_id` is `<peer key>:<message id>`. Rows come from
  the same mapping and persistence code as `import-telegram`, storing each
  message's raw TL payload in `message_raw` (`raw_format =
  "telegram_tl_layer_<N>"`) and pending attachment slots for downloadable media.
  The archive schema does not change.

## Failure handling

- **FLOOD_WAIT.** The client waits it out. A wait longer than 5 minutes writes
  the checkpoint, pauses the run with `PauseSyncWithCheckpoint`, and exits. The
  deadline (at most 24 hours) goes to
  `tokens/.telegram_<sha256(user_id)[:12]>.cooldown`, as Omi saves a provider
  cooldown. Until it passes, `WithSession` refuses to connect, a sync records a
  paused run without a request, and the daemon job returns
  `ErrDeferUntilNextTrigger`.
- **Revoked session** (`AUTH_KEY_UNREGISTERED`). The run fails with "run
  add-telegram again" and records the attempt, as Matrix does for an unknown
  token.
- **No access to a chat** (`CHANNEL_PRIVATE`, `CHAT_FORBIDDEN`,
  `USER_BANNED_IN_CHANNEL`, `CHANNEL_INVALID`). The chat is skipped and
  reported; the run stays successful. See decision 5.
- **One chat fails** for another reason. Later chats still run and keep their
  cursors. The run is marked failed and the command exits non-zero with an
  aggregate error.
- **Attachment storage fails** (such as a full disk). The account's run stops,
  because the other chats would fail in the same way. The cursor stays before
  the page, so the next run downloads the missing files.
- **Cancellation.** Messages commit in 50-message batches and the cursor
  checkpoints after each page; already-committed rows deduplicate on resume.
  The checkpoint write uses `context.WithoutCancel`.

## Security and privacy

A user session has no scope. It gives full access to the account and does not
expire until it is logged out. Telegram reviews accounts that use unofficial
clients and bans accounts for flood and spam.

- **Read-only guard.** gotd middleware with an allowlist of MTProto methods.
  Any other method, such as `messages.sendMessage`, `messages.readHistory`,
  `channels.joinChannel`, or `messages.deleteMessages`, fails before it is
  sent. No other source has this guard; the size of the session's access
  justifies it.
- **Identity.** The device is named "msgvault" and does not pose as an
  official client. It has no "read-only" label, because a Telegram session
  cannot be limited.
- **Load.** One chat at a time, at most one request per second, and never
  `contacts.resolveUsername`.
- **Secrets.** The API hash and the session live only in the token file and
  never in logs or `config.toml`.
- **Logs.** Errors and logs carry peer keys and counts, never message text.

## Documentation and rollout

Each phase is one pull request with its own user documentation and a
`docs/changelog.d/` note. The author runs each phase against their own account
and states the result in the pull request.

1. **Text sync.** `add-telegram`, `list-telegram-chats`, `sync-telegram`, the
   read-only client, the cursor, chat selection in `config.toml`, FLOOD_WAIT
   handling, and logout in `remove-account`.
2. **Raw payload.** Keep `message_raw` (`raw_format = "telegram_tl"`, the TL
   binary encoding), as every other chat sync does. It comes right after text
   sync, because messages synced without it can get it only by reading history
   again. gotd JSON does not decode back to the same message.
3. **Chat checklist.** `select-telegram-chats`. See Future improvements.
4. **Schedule.** `[telegram] enabled` and `schedule`, and a singleton,
   preemptible `telegram-sync` job in `SchedulerJobNameForSource` for "sync
   now" in the Web UI. The job is not named `telegram`, because that is the
   export source type. Earlier job mappings did not bump
   `api.APISchemaVersion`, and this one does not either.
5. **Media.** `upload.getFile` in the allowlist, the keys `media` and
   `max_media_mb`, and `--no-media`. See Media.
6. **Media backfill.** A separate command for media of stored messages and
   failed downloads. See Media.

There is no feature gate: the project does not hide new sources. After phase 1
nothing runs until the user runs `add-telegram`. After phase 4 the job runs
only with `enabled = true` and a non-empty `schedule`.

## Decisions

The feature owner made these decisions.

#### 1. Source for sync

**Options:** [A] the export source, `telegram`; [B] a separate source.
**Decision:** B. `telegram_sync` / `user<id>`.
**Reason:** Slack (`slackdump` and `slack`) and Discord (`discord_package` and `discord`) do the same. One source would mix a fixed snapshot with a changing copy. A message in both appears twice; a collection groups the two sources.

#### 2. Start point of a chat sync

**Options:** [A] continue after the last exported message; [B] ignore the export.
**Decision:** B.
**Reason:** Slack and Discord do not read the export source. Duplicates are permitted (decision 1).

#### 3. Depth of the first sync

**Options:** [A] an `initial_days` config key; [B] the full history, or `--after` when the user gives it.
**Decision:** B.
**Reason:** no other source has a first-sync window in the config.

#### 4. `--after` after an interrupted first sync

**Options:** [A] keep the date in the cursor for chats that the run did not reach; [B] the user repeats the same `--after`.
**Decision:** B. The user documentation says so.
**Reason:** `sync-discord` works in this way. `--after` never moves the cursor of a chat that already has messages.

#### 5. A chat that the account can no longer open

**Options:** [A] count it as an error of the run; [B] skip it, report it, and keep the run successful.
**Decision:** B for `CHANNEL_PRIVATE`, `CHAT_FORBIDDEN`, `USER_BANNED_IN_CHANNEL`, and `CHANNEL_INVALID`.
**Reason:** leaving or being removed from a chat is not a program error; `sync-slack` skips such channels (`slack_channel_gone`).

#### 6. Takeout session

**Options:** [A] read history in a takeout session, with softer limits for bulk reads; [B] read in the ordinary session.
**Decision:** B. A can come later if first syncs hit flood limits.
**Reason:** the user must confirm a takeout in another client, and Telegram can delay access (`TAKEOUT_INIT_DELAY`). It helps only a first large download, which an export already covers.

#### 7. Client library

**Options:** [A] TDLib, the official client library; [B] `gotd/td`.
**Decision:** B.
**Reason:** TDLib needs CGO and a large native build, and it keeps its own local database.

#### 8. New Secret Chats and Incoming Calls

**Options:** [A] turn them off after login with `account.changeAuthorizationSettings`; [B] do not change them.
**Decision:** B, for now. The user turns them off in Settings > Devices.
**Reason:** login cannot set them, and A adds the first write method to the read-only allowlist.

#### 9. How the user finds chat keys

**Options:** [A] an interactive selector that writes `config.toml`; [B] a `list-telegram-chats` table; [C] B with a `--toml` flag.
**Decision:** B now, A as phase 3. C is not done.
**Reason:** IMAP has `list-folders` for the same need. A chat key is a number that the user does not see in Telegram, so a checklist follows.

#### 10. Where to explain the config keys

**Options:** [A] a hint under the table; [B] the command help.
**Decision:** B.
**Reason:** the output stays a plain table that `awk` or `cut` can read.

#### 11. Session in backups

**Options:** [A] exclude `tokens/telegram_*.json` in the backup code; [B] keep the session outside `tokens/`; [C] include it, as other tokens, and document the risk.
**Decision:** A, in a separate pull request after the schedule.
**Reason:** the session has full access and no expiry, and backups stay for years. A restored session next to the original makes Telegram revoke the key (`AUTH_KEY_DUPLICATED`) and can flag the account. A new login is one QR scan. `go.kenn.io/kit/backup` copies the whole `tokens/` directory and has no exclude option, so the change is larger than the schedule.

## Known issues

- **`backup --include-tokens` copies the session.** Until decision 11 is
  done, a backup holds the Telegram session.

- **`--after` is not kept after an interrupted first sync.** A rerun without
  `--after` downloads the whole history of chats that the first run did not
  reach. The user documentation tells the user to repeat `--after`. See
  decision 4.
- **Lost access is not recorded.** A chat without access looks like a quiet
  conversation in the Web UI and the TUI. `sync-discord` records
  `container_inaccessible_since`; Telegram sync does not. See decision 5.

## Future improvements

### Chat checklist selector

`select-telegram-chats` shows the chats as a checklist (`huh`) and writes
`[telegram] chats` with `config.EditConfigFile`, as `setup` does. It reads the
rows through a new `list-telegram-chats --json` and does not run against a
remote daemon.

### Media

1. Each history page downloads its media into the slots `photo`, `file`, and
   `contact_vcard` of `import-telegram`, and skips a slot that already has a
   file. A photo uses its largest size. A contact is a vCard built from the
   message. Video thumbnails are not downloaded. View-once and
   self-destructing media is marked `unavailable`, because the sender meant it
   to disappear.
2. Only `media` (default `false`) and `max_media_mb` (default 8, as in
   Telegram Desktop export) apply. Telegram has no `media_scope` or
   `media_max_participants`; add them when users ask.
3. gotd follows FILE_MIGRATE itself. The downloader sleeps through any
   FLOOD_WAIT, so the sync wraps `upload.getFile` and returns a FLOOD_WAIT
   longer than the middleware wait as a pause. The page cursor moves only
   after the page's media, as in Slack. A run that stops in the middle of a
   page reads the page again, which gives fresh file references, and downloads
   only what is missing. The daemon can preempt the job for the same reason.
   The wrapper also ends a download when the rate limiter reports that the
   deadline is too close. The downloader would retry that error without a
   limit, and each retry reserves another second of the shared rate limit.
4. If a connection drops and cancels a download, the next sync resumes the unfinished page.
   A failed or short download otherwise marks the slot `failed`, counts as a run
   error, and the sync continues. A file storage error stops the sync. Matrix
   does not count media errors because it retries them; Telegram
   does not retry yet.
5. The sync skips media disabled by policy or `--no-media` and does not retry failed or skipped slots.
   File references expire, so that needs a refetch of each message by id,
   and the message can be deleted, edited, or out of reach by then. A
   separate backfill command, like `backfill-slack-media`, will handle it.

### Session replacement that survives a failure

`add-matrix` stages a new login in a pending file, logs out the old device,
and then promotes the file, so a retry finishes an interrupted replacement.
`add-telegram` does not yet. If `SecureReplaceFile` returns
`atomicfile.ErrPublished`, it logs out the new session; if the old session's
logout fails, that session stays in Settings > Devices without a key in
msgvault. The fix is the Matrix pattern.

### Session handoff when the daemon fails

If the CLI cannot hand the new session to the daemon, the session stays in
Settings > Devices without a msgvault record. `add-telegram` reaches the daemon
before it shows the QR code, as `add-account` does for Gmail, so a daemon that
is down stops the command before login. A daemon that fails after login needs
the CLI to log out a session that the daemon did not confirm.

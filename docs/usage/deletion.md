---
last_edited: "2026-12-24"
title: Deleting Email
description: Stage messages for deletion, review manifests, and delete mail from Gmail, IMAP, or Microsoft Graph mail.
---


You can remove unwanted mail from Gmail, IMAP, or Microsoft Graph mail while keeping the archived message, raw content, and downloaded attachments. Deletion happens in three separate steps:

1. **Stage** a precise set of messages in a pending manifest.
2. **Review** that manifest and check your archive.
3. **Execute** the batch with `delete-staged` and explicit remote-deletion consent.

Executing a batch records which messages were deleted at the source without purging their archived content. You can still open and export those messages:

```bash
msgvault search "old receipt" --deletion-scope deleted
msgvault search "old receipt" --deletion-scope any
```

Use `deleted` to select source-deleted messages, or `any` to include active and source-deleted messages together. Removing an account or purging local data is a separate operation and can remove archive content.

## Stage from the CLI

Preview matching mail with `--dry-run` before you create a deletion batch:

```bash
msgvault stage-delete 'from:newsletter@example.com before:2024-01-01' --dry-run
msgvault stage-delete 'from:newsletter@example.com before:2024-01-01'
msgvault show-deletion BATCH_ID
```

CLI query staging uses the same search language as `msgvault search` and matches active messages only. If a query hits items that this staging path cannot delete, such as chats, meetings, or mail from IMAP or file imports, msgvault reports and skips them. The remaining targets must belong to one source. When several accounts match, narrow the query with `--source-id`:

```bash
msgvault stage-delete 'label:Newsletters' --source-id 3 --dry-run
```

MCP query staging also includes IMAP mail; see [staged deletion via MCP](chat.md#staged-deletion-via-mcp).

Staging by words in message text needs a complete full-text index. While msgvault checks or rebuilds the index, it refuses and asks you to try again.

If you already have internal message IDs, stage them directly:

```bash
msgvault stage-delete --ids 123,456,789 --dry-run
msgvault stage-delete --ids 123,456,789
```

`--ids` accepts positive internal message IDs, not Gmail provider IDs, and cannot be combined with a query or `--source-id`. Missing, source-deleted, and unsupported targets are skipped and reported. Staging by explicit ID works without a ready analytical or full-text cache, while query staging waits for a complete search index.

Both CLI staging paths resolve Gmail and Microsoft Graph mail targets. Graph mail accounts are the ones added with `add-o365 --graph`. Creating a manifest never executes it.

## Stage in the Web UI

You can review and stage deletions directly from the **Messages** view:

1. In **Messages**, select individual rows or all rows matching the current filter.
2. Choose **Review deletion…**, or press `d` or `D`. The review dialog displays server preflight counts, exclusions, and expiration.
3. Optional: select **Dry run** to see what would be staged without creating a batch.
4. Select **Stage N messages** to create the batch and view its ID and counts, then select **Done** to return to **Messages**.

The **Staged deletions** workspace lists batches by date, message count, and status. Select a row to inspect its account, description, and failed message IDs. If the account cannot be read, the panel shows "Account unavailable". Select **Cancel batch** and confirm to cancel the batch immediately. The sidebar shows **Staged deletions** while a listed batch is pending, running, or failed, and **Go to Staged deletions** in the command palette always opens the history. Executing a staged batch still requires the CLI command described below.

Each batch deletes mail from one account, so you can't stage a selection that holds Gmail or Microsoft mail from two or more. The review dialog names the accounts and disables **Stage N messages**. Changing the account filter clears your selection. In the TUI, press `A` to choose one account before you stage.

## Stage bulk deletions from aggregate groups

To clean up an inbox quickly in the TUI, use the aggregate views. Open **Senders**, **Domains**, or **Labels**, highlight the group you want to remove (for example, a prolific spam sender or an unwanted mailing list), and press `D` to stage every message in that group at once.
<figure class="screenshot" data-lightbox>
  <img src="/docs/assets/generated/tui-deletion.svg" alt="msgvault TUI deletion confirmation dialog showing bulk staging of all messages from a sender" loading="lazy">
</figure>
A confirmation dialog shows exactly how many messages are about to be staged. Nothing is deleted until you explicitly run `msgvault delete-staged`.

## Stage selected messages in the TUI

For finer control, drill into any group, press `Space` to select individual rows, and press `d` to stage only the selected messages.
<figure class="screenshot" data-lightbox>
  <img src="/docs/assets/generated/tui-selection.svg" alt="msgvault TUI with rows selected for deletion staging" loading="lazy">
</figure>

## Stage with MCP

You can stage deletions through the [MCP server](/docs/usage/chat/) by asking an AI assistant such as Claude to find and stage messages for you. For example:

- *"Stage all messages from noreply@linkedin.com for deletion"*
- *"Stage all promotional emails older than 2024-01-01"*

Owner MCP sessions can also list batches and read lifecycle receipts without enabling writes. The MCP `stage_deletion` tool creates a manifest through the selected daemon in the same format as TUI-staged deletions. Nothing is deleted until you run `msgvault delete-staged` from the CLI. See [staged deletion via MCP](chat.md#staged-deletion-via-mcp) for details.

## Stage with the HTTP API

Web dashboards and automation scripts can stage deletion manifests through the [web API](/docs/api-server/#post-apiv1deletions) without building a manifest by hand. `POST /api/v1/deletions` accepts structured filters, internal message IDs, or both, resolves the provider IDs on the server, and supports `"dry_run": true` to preview the count and a sample before writing anything. Any ID that does not resolve to a live deletable Gmail or Microsoft Graph mail message with a provider message ID is omitted, and the reported count reflects the targets resolved by the daemon.

How you stage depends on the request shape. An explicit `message_ids` list stages directly. Filter-based staging requires a preflighted selection: send the reviewed predicate to [`POST /api/v1/explore/preflight`](/docs/api-server/#post-apiv1explorepreflight) to obtain a single-use `operation_token` (valid for five minutes), then stage with the same selection and token. A non-dry-run filter request without a preflighted selection is rejected with `428 preflight_required`.

You can also list and cancel staged manifests through the API:

```bash
curl -H "Authorization: Bearer $MSGVAULT_API_KEY" \
  http://localhost:8080/api/v1/deletions

curl -X DELETE -H "Authorization: Bearer $MSGVAULT_API_KEY" \
  http://localhost:8080/api/v1/deletions/20260706-153000-old-newsletters-a1b2
```

Staging through the API still only creates or cancels local manifests. Remote deletion still requires running `delete-staged` with CLI consent, configured durably or supplied for one command as described below.

## Review and execute staged deletions

Each staged deletion creates a manifest that records exactly which messages are affected. Review pending batches before you execute them:

```bash
# List pending deletion batches
msgvault delete-staged --list

# Execute deletion for a Gmail account (moves to trash by default)
msgvault delete-staged --account you@gmail.com

# Move staged IMAP messages to the server's Trash folder
msgvault delete-staged --account you@fastmail.com

# Move staged Microsoft Graph mail messages to Deleted Items
msgvault delete-staged --account you@company.com

# Permanently delete Gmail messages instead of moving them to trash
msgvault delete-staged --account you@gmail.com --permanent
```

By default, Gmail and IMAP move messages to Trash. Gmail keeps trash for 30 days; IMAP recovery and retention depend on your server. IMAP uses the server's discovered Trash folder and falls back to a folder named `Trash`. If that move fails, the batch records the failure instead of switching to permanent deletion. Microsoft Graph mail moves messages to Deleted Items, where you can restore them in Outlook. A later sync keeps those messages marked as deleted while they stay in Deleted Items. Gmail and IMAP follow the same rule: sync clears the deleted mark when it confirms the message is outside Trash.

For IMAP messages without a Message-ID, a restored copy is ingested as a new message and the original remains marked.

Pass `--permanent` to request irreversible deletion. Gmail uses its batch API, and IMAP runs `UID STORE \Deleted` followed by `UID EXPUNGE` for each message. Permanent IMAP deletion requires UIDPLUS and is refused when the server lacks it. Microsoft Graph mail calls `permanentDelete` for each message, and you cannot restore those messages in Outlook. Dry-run mode works for all providers.

Moving IMAP mail to Trash needs a server that supports MOVE or UIDPLUS. Without either, msgvault refuses rather than risk removing other messages.

An IMAP batch works only while each mailbox keeps the message numbering it had at your last sync. If the server renumbers a mailbox after you stage a batch, msgvault leaves its messages alone and records the failure. Batches staged by a version that did not record the numbering are refused too. In both cases, sync the account and stage the messages again.

Before msgvault moves or deletes an IMAP message, it checks that the message is still in the folder where you staged it. If you moved or deleted it in the meantime, msgvault leaves the archive as it is and counts the message as failed. The next sync shows where the message is.

## Enable remote deletion

Remote deletion is opt-in. Before running `delete-staged`, enable it in the invoking CLI's configuration or pass consent for a single command. Staging and review do not require this setting.

For durable consent, add a `[deletion]` section to the invoking CLI's `config.toml`:

```toml
[deletion]
remote_enabled = true
```

In the Web UI, turn on **Settings → Advanced → Allow deletion from the source server** to write the same setting to the daemon's `config.toml`. It applies to `delete-staged` runs on the daemon's host that use that config. A CLI on another machine still needs consent in its own config.

To allow remote deletion for one command instead, set the environment variable:

```bash
MSGVAULT_ENABLE_REMOTE_DELETE=1 msgvault delete-staged --account you@gmail.com
```

When remote mode is configured, the invoking CLI forwards its effective consent for that operation. The remote daemon's own `[deletion]` section is not server policy for a command invoked elsewhere. Staging, listing, inspecting, and dry-running deletion batches remain ungated, so you can always inspect exactly what is staged before enabling execution.

## Upgrade OAuth permissions

When you first run `delete-staged --permanent` on a Gmail account, your OAuth token likely has only read and modify permissions. Permanent Gmail batch deletion requires full Gmail access (the `mail.google.com` scope). msgvault detects this automatically and prompts you to upgrade:

```
======================================================================
PERMISSION UPGRADE REQUIRED
======================================================================

Batch deletion requires elevated Gmail permissions.

Your current OAuth token was granted with limited permissions that
don't include batch delete. To proceed, msgvault will re-authorize
this account with full Gmail access (mail.google.com scope). Your
existing token keeps working until the new grant succeeds.

This elevated permission allows msgvault to permanently delete
messages in bulk. You can revoke access anytime at:
  https://myaccount.google.com/permissions

Upgrade permissions now? [y/N]:
```

If you answer `y`, msgvault opens your browser for re-authorization. If you answer `N`, it cancels cleanly with no side effects. You can revoke the elevated permission at any time from your [Google Account permissions page](https://myaccount.google.com/permissions).

If you have a legacy token from before scope tracking was added, msgvault detects the insufficient scope from the API response and shows the same prompt. Moving Gmail messages to Trash does not require this elevated scope.

Microsoft Graph mail accounts sync with the `Mail.Read` permission. The first time you run `delete-staged` on a Microsoft Graph account, msgvault asks to upgrade the token to `Mail.ReadWrite` for both Trash and `--permanent`. If you answer `y`, msgvault opens your browser to grant it, and your existing token keeps working until the new grant succeeds. Your Entra app registration must list the delegated `Mail.ReadWrite` permission.

On a host without a browser, use device-code sign-in:

```bash
msgvault delete-staged BATCH_ID --headless
```

Open the printed sign-in URL on another device and enter the code. The `--headless` flag applies to Microsoft Graph permission upgrades only.

With a local daemon, the CLI completes the Gmail or Microsoft Graph permission upgrade before starting the deletion worker. With a remote daemon, sign-in runs on the daemon host because that host owns the token, and `--headless` is forwarded to that worker for Microsoft Graph accounts.

IMAP accounts do not need a permission upgrade. IMAP credentials already have full mailbox access, so `delete-staged` works without re-authorization.

## Resume interrupted deletions

If execution stops partway through due to a network error, Ctrl+C, or a scope error, run the same command again to pick up where it left off. msgvault tracks failed messages individually and retries them on the next run before continuing with the remaining messages.

## Retry failed messages

If the mail server refuses some messages, `delete-staged` finishes the rest of the batch, exits non-zero, and prints the command that retries it. The batch shows as `partly failed (4 deleted, 2 failed)`, or `failed` when nothing was deleted:

```bash
# Retry only the failed messages in one batch
msgvault delete-staged BATCH_ID

# Retry a batch that was started with --permanent
msgvault delete-staged BATCH_ID --permanent
```

A retry asks for the same confirmation as the first run and must use the same mode, Trash or `--permanent`. Without a batch ID, `delete-staged` retries failed batches only when no pending or in-progress batch matches, so newly staged mail runs first. To give up on messages that never delete, cancel the batch.

If msgvault rejects a batch because its account or messages no longer match the archive, you can't retry it. Stage the messages again. Do the same for failed messages in batches that earlier versions marked completed.

## Cancel deletions

You can cancel a specific batch or cancel all pending, in-progress, and failed batches. Messages already deleted at the source stay deleted:

```bash
# List available batches
msgvault cancel-deletion

# Cancel a specific batch
msgvault cancel-deletion <batch-id>

# Cancel all pending, in-progress, and failed batches
msgvault cancel-deletion --all
```

!!! danger
    Permanent deletion cannot be undone on the remote mail server (Gmail or IMAP provider). Always verify your local archive is complete before permanent deletion. Use `msgvault verify` to check integrity. Executing a remote-deletion manifest preserves the archived copy.


## Purge selected messages from the local archive

Use `msgvault deletion purge` when you want to permanently remove selected
messages from a SQLite archive without touching any remote server. This is the
main path for trimming local imports (such as MBOX, PST, EML, or Maildir) that
cannot be deleted upstream, or for discarding a labeled slice such as old Spam
or automated alerts.

1. Preview the exact count, estimated size, and affected sources with `--dry-run`:

   ```bash
   msgvault deletion purge --label IPCamera --dry-run
   ```

   Pass `--source-id` to narrow a `--label` purge to one source, or pass
   `--ids 101,102,103` to target specific internal message IDs returned by
   `msgvault search <query> --json`.

2. Run the purge and confirm when prompted (or pass `--yes` for non-interactive runs):

   ```bash
   msgvault deletion purge --source-id 2 --label IPCamera
   ```

   Offline imports and retired/history-only sources purge directly. Active
   messages in synced sources (such as Gmail, IMAP, or Microsoft 365) require
   `--include-synced`, because a future sync may re-archive them. Every matching
   local row state (active, source-deleted, and dedup-hidden) is removed, while
   managed draft rows stay intact. If a purged message was a deduplication
   survivor, duplicates hidden in other sources stay hidden unless deduplication
   is undone.

3. Rebuild each enabled cache after the purge finishes:

   ```bash
   msgvault cache build --full-rebuild
   msgvault embeddings build --full-rebuild
   ```

Like `gc`, `deletion purge` is SQLite-only, writes `msgvault.db.purge-backup-<timestamp>`
beside the database by default (unless `--no-backup` is passed), compacts the
database with `VACUUM`, sweeps unreferenced loose attachment blobs, and triggers
automatic repack maintenance for packed blobs. Take a full
[backup](backup.md) first if you need to restore deleted attachment files. To
remove an entire imported source instead, run `msgvault account remove`.

## Mark messages deleted without purging yet

Use [`msgvault deletion mark`](../cli-reference.md#deletion-mark) to mark
specific archived messages as deleted at the source by internal message ID
without running a database compaction right away. Marked messages disappear
from search immediately, and a later `msgvault gc` purges them together in one
pass. The command validates every ID before writing, never contacts remote
providers, and supports `--undo` to clear a mark before `gc` runs:

```bash
msgvault deletion mark --ids 101,102,103
msgvault deletion mark --ids 101 --undo
```

Re-syncing a live source whose importer restores reappearing messages clears
the mark if the message is synced again before `msgvault gc` runs.

## Mark mail you deleted from a local mail store

Maildir, mbox, EML, and Apple Mail imports never remove archived messages, so
mail you delete from the mail store stays in search. Use
[`msgvault deletion mark-missing`](../cli-reference.md#deletion-mark-missing)
with a listing of the messages the mail store still holds. Run it with
`--dry-run` first and check the messages it names, because `gc` removes marked
messages for good. To undo a wrong mark before running `gc`, pass the printed
ID to `msgvault deletion mark --undo --ids` or rerun with a complete listing.

## Permanently purge source-deleted mail from the local archive

Use `gc` only when you also want to discard local copies of messages already marked deleted at their source. Without `--label`, it purges those messages across the entire SQLite archive, compacts the database, removes attachment files that no remaining message references, and erases quoted excerpts and source links from [person fact evidence](people-automation.md#understand-and-correct-automatic-facts) for the purged messages. Active messages and messages hidden only by deduplication stay in the archive.

Pass `--label` to purge only source-deleted messages carrying a matching label (case-insensitive exact name match) and keep all other source-deleted messages. Repeat `--label` to match messages carrying any of the listed labels. For example, if you keep source-deleted Trash copies in the archive and enable `gmail_skip_spam_trash` in [configuration](../configuration.md#accounts), you can purge expired Spam alone:

```bash
msgvault gc --label SPAM
```

`gc` does not contact providers or execute pending deletion batches. It has no account filter, date filter, or dry-run flag, and it is not available for PostgreSQL archives.

1. If you need a recoverable copy, back up the archive database **and attachment storage** before purging. The automatic GC backup contains only SQLite data and cannot restore attachment bytes removed during cleanup.
2. Run the command with the `--label` flags you chose and confirm the local purge:

   ```bash
   msgvault gc --label SPAM
   ```

   To purge every source-deleted message instead, run `msgvault gc` with no `--label` flag.

3. After a purge, rebuild each cache you use:

   ```bash
   msgvault build-cache --full-rebuild
   msgvault embeddings build --full-rebuild
   ```

You need the second rebuild only if you use embeddings. By default, GC writes `msgvault.db.gc-backup-<timestamp>` beside the database before deleting rows. Pass `--yes` to skip the confirmation prompt; pass `--no-backup` to skip that SQLite backup. A backup failure stops deletion.

If attachment cleanup fails after rows have been deleted, `gc` reports the partial result. Running `gc` again retries unreferenced loose files even when no source-deleted messages remain.

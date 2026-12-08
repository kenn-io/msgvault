### Bug fixes

- New Beeper syncs now archive each message of a merged chat once under its owning account's source, stopping duplicate copies from landing in the Beeper source and every member account's source. Messages from accounts skipped by `accounts` or `exclude_accounts` are no longer archived through other accounts in the same merged chat. Messages that omit `accountID` are still kept by each synced account that lists the container, and duplicate copies already written by earlier versions remain in the archive.

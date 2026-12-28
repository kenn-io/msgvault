### Bug fixes

- When Beeper Desktop is closed, `msgvault source beeper sync` now tells you to open it. Before, the hint was about msgvault's own daemon.
- When you log an account such as WhatsApp out of Beeper, sync now asks you to reconnect it. Before, it reported a Beeper reinstall and paused the account. If an account is already paused, reconnect it and run `msgvault source beeper sync --account <id>` once. If its saved message IDs no longer match Beeper, sync stays paused until you run `msgvault source beeper sync reanchor --account <id>` and apply the result with `--yes`.
- If your Beeper reply failed to send, the question it answers now stays in `msgvault loops list`. Each sync rechecks messages from the last 24 hours, or further back after a gap between syncs, up to 50 pages per chat. If a reply outside that range has failed or gone through since, run `msgvault source beeper sync --full` to update it.
- You can now find a Beeper message by the title or summary of a link in it.
- Chats you merge in Beeper now stay merged in msgvault. If messages already moved back to the original chats, run `msgvault source beeper sync --full` once.
- When you save or rename a contact, Beeper sync now updates the name on old and new messages. The new name replaces a phone number, an internal ID, or an earlier name that msgvault recorded from the same chat on the same Beeper account. Names from your address book still win, and a name stored before msgvault recorded where names came from, or recorded only in a chat that no longer syncs, stays.

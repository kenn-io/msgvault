### Bug fixes

- When Beeper Desktop is closed, `msgvault sync-beeper` now tells you to open it. Before, the hint was about msgvault's own daemon.
- When you log an account such as WhatsApp out of Beeper, sync now asks you to reconnect it. Before, it reported a Beeper reinstall and paused the account. Accounts already paused resume on their own once their saved messages match Beeper again.
- If your Beeper reply is still sending or failed to send, the question it answers now stays in `msgvault loops list`. Each sync rechecks messages from the last 24 hours. If an older reply has gone through since, run `msgvault source beeper sync --full` to update it.
- You can now find a Beeper message by the title or summary of a link in it.
- Chats you merge in Beeper now stay merged in msgvault. If messages already moved back to the original chats, run `msgvault source beeper sync --full` once.
- When you save or rename a contact, Beeper sync now updates the name on old and new messages. Names from your address book still win.

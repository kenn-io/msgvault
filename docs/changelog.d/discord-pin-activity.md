### Bug fixes

- When someone else pins your Discord post, the pin no longer counts as a reply, so it no longer updates the channel's last personal activity. The pin notice still records which message was pinned. To correct pins archived earlier, run `msgvault sync-discord <guild-id> --full`.

### Bug fixes

- Pinning an old Discord post no longer counts as a reply to it, so the channel's last personal activity stays put. The pin notice still records which message was pinned. To correct pins archived earlier, run `msgvault sync-discord <guild-id> --full`.

### Improvements

- Slack, Discord, Teams, and Beeper syncs no longer stall other archive writes while room activity is recalculated. New messages update a room's activity without rescanning its whole history, and member-count or other metadata changes no longer trigger a rescan.

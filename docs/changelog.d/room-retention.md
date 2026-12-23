### New features

- Set a Slack, Slackdump, Beeper, Discord or Teams room to `stub` to keep
  your messages, direct replies and mentions, or `skip` to stop adding
  messages. Both tiers preserve the roster and existing history.
  Discord sync reports a channel error for `stub` rooms until you
  add your numeric user ID with `identity add`. After returning
  to `full` or `cold`, sync with `--full` or reimport the export.

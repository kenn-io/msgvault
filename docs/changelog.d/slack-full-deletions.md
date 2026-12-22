### Bug fixes

- `msgvault sync-slack --full` now marks messages and replies that Slack no longer returns as deleted, keeping their text and files, once it reads a whole channel in one run. Channels with history hidden by Slack's free plan limit get no such marks.

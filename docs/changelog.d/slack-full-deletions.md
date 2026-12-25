### Bug fixes

- `msgvault sync-slack --full` now marks messages and replies that Slack no longer returns as deleted, keeping their text and files, once it reads a whole channel in one run. A channel's first complete read does the same without `--full`. Until a `--full` repair finishes, running `--full` again continues it and doesn't recheck finished channels. Channels with history hidden by Slack's free plan limit get no such marks.

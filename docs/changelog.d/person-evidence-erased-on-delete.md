### Bug fixes

- Removing an account, running `gc`, purging a channel, or deleting dedup-hidden
  messages now also erases the text that people fact evidence quoted from those
  messages. Upgrading erases text left behind by earlier removals. The Web UI
  shows such evidence as "Excerpt unavailable".

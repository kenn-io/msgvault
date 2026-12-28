### Bug fixes

- People sweeps and briefs now skip drafts, unsent chats, list mail, and
  no-reply mail. They no longer read hidden text in HTML messages. Set
  `exclude_list_messages = false` to include list mail. Sweeps recheck existing
  facts and briefs after new activity or, by default, every 24 hours.

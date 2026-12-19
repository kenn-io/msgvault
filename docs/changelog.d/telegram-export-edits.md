### Bug fixes

- Re-importing a Telegram Desktop export now updates archived messages marked
  as edited and makes the revised text searchable. Start with your newest
  export because older archives lack edit times. The first re-import rewrites
  these edited messages and counts them as updated even when the text is
  unchanged. Imports paused before the upgrade restart from the first chat.

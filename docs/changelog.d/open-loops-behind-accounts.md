### Improvements

- Open loops now name email and chat accounts with an enabled sync schedule that
  have never synced or last synced more than 36 hours ago, because their newer
  messages may be missing. Accounts without a schedule and accounts the config
  excludes are not named. See
  [Accounts that are behind](usage/open-loops.md#accounts-that-are-behind).

### Bug fixes

- Gmail sync no longer spends up to a minute per message, on every run and before
  new mail, on remote images that keep failing. It retries less and less often,
  gives up after about three days, and does not retry images that can never be
  saved.
- The 30 MB limit for the remote images of one message now also holds when they
  are downloaded in several attempts.

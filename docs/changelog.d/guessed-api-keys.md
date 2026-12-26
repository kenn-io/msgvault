### Bug fixes

- The rate limit now also slows down guessing of short API keys. Before, wrong
  guesses were refused, but the right key always worked at once. API keys with at
  least 20 characters and commands on the daemon's own computer are not affected.

### Improvements

- On SQLite archives, finishing an embedding pass or switching search indexes no
  longer waits for other writes when there is no change journal to clear.

### Improvements

- People sweeps and person-scoped visual search look up a person's roles on
  only the messages in each batch. On large archives a batch could take tens
  of seconds; it now depends on the batch size, not the archive size.

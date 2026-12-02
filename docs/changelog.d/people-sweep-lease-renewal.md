### Bug fixes

- The people sweep now keeps its claim on a person for as long as it works on
  them. On a large archive, gathering one person's evidence could outlast
  `lease_duration`, and the same scheduled run then claimed that person again
  and repeated the work up to `work_batch_size` times without making a
  request. If a person's claim is lost anyway, the run moves on to other
  people and retries that person in a later run.

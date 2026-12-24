### Bug fixes

- `delete-staged` now reports a batch as partly failed or failed when the mail server refuses some messages, and exits non-zero. Previously it could say "Deletion complete!" and mark the batch completed while that mail was still on the server. Run `msgvault delete-staged <batch-id>` to retry only the failed messages, adding `--permanent` if the first run used it. You can also cancel a failed batch.

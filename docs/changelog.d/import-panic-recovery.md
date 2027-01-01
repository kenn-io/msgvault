### Bug fixes

- After an import stops with an internal error, the same source can be imported again without restarting the daemon. The import is recorded as failed, and the next one resumes from the last checkpoint.

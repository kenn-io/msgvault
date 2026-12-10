### Bug fixes

- The daemon answers requests right after it starts again on SQLite archives with a long history of failed syncs. The check for sources that keep failing no longer reads every completed sync once per failed one, and it runs in the background instead of before the API server starts.

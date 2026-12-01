### Improvements

- Incremental Discord, Beeper, and Slack syncs run faster and put less load on PostgreSQL and SQLite by indexing Discord snowflake ranges, batching catalog and existence checks, and skipping unchanged message and conversation metadata rewrites.

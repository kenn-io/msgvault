### Improvements

- Slack syncs write each fetched page in one database transaction, so initial imports write several times less to disk. If a message fails or a sync is interrupted, the page rolls back and the next sync fetches it again.

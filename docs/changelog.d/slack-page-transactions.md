### Improvements

- Slack syncs write each fetched page in one database transaction, so initial imports write several times less to disk. If a message fails, its page rolls back and the next sync fetches it again. An interrupted file download preserves completed messages and retries the rest.

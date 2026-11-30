### Improvements

- Slack syncs write each fetched page in one database transaction, so initial imports write several times less to disk. If a page fails partway, none of its messages are kept and the next sync fetches the page again.

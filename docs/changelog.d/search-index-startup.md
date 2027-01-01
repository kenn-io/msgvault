### Bug fixes

- On SQLite, searches in the web UI and through the API no longer silently miss messages that an interrupted index build or an upgrade left out of the search index. The daemon now fills such gaps when it starts.

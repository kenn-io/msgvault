### Bug fixes

- On PostgreSQL, full-text searches without accents now find accented words
  (for example, `reunion` finds "Réunion" and `resume` finds "résumé"), matching
  SQLite. Existing PostgreSQL archives re-index full-text search entries once
  after upgrading to schema version 92.

### Bug fixes

- Search filters, metadata search, and people search now ignore letter case in
  every script, along with Latin and Greek accents, on SQLite, PostgreSQL, and
  analytics views. `strasse` finds Straße, `oyvind` finds Øyvind, and `отчет`
  finds ОТЧЁТ in names, subjects, organizations, filenames, meeting action
  items, and labels. Metadata search on SQLite and grouped views that use the
  analytics cache also match message previews this way. Full-text search is
  unchanged, including in grouped views, and doesn't cover previews. On
  PostgreSQL, free-text terms in metadata search ignore case but not accents.
  For search filters, grouped views, people completion, contact candidates,
  organization lookup, activity timeline lookup by name, and meeting action
  items, non-`UTF8` PostgreSQL databases match by case only, and `UTF8` databases
  without ICU fold only Latin accents.
  The People directory and filename suggestions always ignore accents.
  After you upgrade, msgvault rebuilds its people directory and filename
  suggestion indexes, plus the metadata search indexes on SQLite, which can
  take time on large archives.

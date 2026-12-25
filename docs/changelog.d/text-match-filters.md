### Bug fixes

- Search filters, metadata search, and people search now ignore letter case in
  every script, along with Latin and Greek accents, on SQLite, PostgreSQL, and
  analytics views. `strasse` finds Straße, `oyvind` finds Øyvind, and `отчет`
  finds ОТЧЁТ in names, subjects, message previews, organizations, filenames,
  meeting action items, and labels. Full-text search is unchanged. On
  PostgreSQL, non-`UTF8` databases match by case only and `UTF8` databases
  without ICU fold Latin accents only. After you upgrade, msgvault rebuilds its
  people directory and filename suggestion indexes, plus the metadata search
  indexes on SQLite, which can take time on large archives.

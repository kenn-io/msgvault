### Bug fixes

- Search filters, metadata search, and people search now ignore letter case in
  every script, along with Latin and Greek accents, on SQLite, PostgreSQL, and
  analytics views. `strasse` finds Straße, `oyvind` finds Øyvind, and `отчет`
  finds ОТЧЁТ in names, subjects, message previews, organizations, filenames, and
  labels. After you upgrade, msgvault rebuilds its people directory and filename
  suggestion indexes, plus the metadata search indexes on SQLite, which can take
  time on large archives.
- People search finds a name from letters in the middle of a word in every
  script, such as `йк` in Зайка. PostgreSQL databases must use `UTF8` encoding and a locale
  other than `C` or `POSIX`.

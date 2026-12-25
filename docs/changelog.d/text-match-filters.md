### Bug fixes

- Find names, subjects, message previews, people, organizations, file names, and
  labels in any letter case and without their accents: `strasse` finds Straße,
  `oyvind` finds Øyvind, and `отчет` finds ОТЧЁТ, on SQLite, PostgreSQL, and
  analytics views alike. The first start after upgrading rebuilds the search
  indexes.

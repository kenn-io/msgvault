### Bug fixes

- `import-emlx` now opens Apple's `Accounts4.sqlite` read-only. A wrong
  `--accounts-db` path is now an error; before, it created an empty database
  file at that path.

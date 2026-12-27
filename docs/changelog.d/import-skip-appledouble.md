### Bug fixes

- `import imazing-csv`, `import eml`, and `import emlx` now skip the hidden `._*` files that macOS writes beside your files on exFAT drives. These files stopped iMazing CSV imports with an `invalid UTF-8` error, added empty messages to EML imports, and counted as errors in Apple Mail imports.

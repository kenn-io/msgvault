### Bug fixes

- `import-emlx` no longer restores macOS Finder metadata (`.DS_Store` or `._*` files) as a missing Apple Mail attachment. The attachment stays unresolved until Apple Mail has downloaded the real file.

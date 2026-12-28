### Bug fixes

- `import-pst` now exits 1 when a finished import left anything out, including items still missing from an earlier run of the same PST. Before, it could list them under "Not imported" and still exit 0.

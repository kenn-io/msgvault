### Bug fixes

- `add-hex` and `sync-hex` now fail and report the full path when the `meetings_dir` you set in `[[hex]]` does not exist, instead of succeeding with no meetings. Relative `meetings_dir` paths now resolve against the config directory even without `--config`. A missing default folder still counts as empty.

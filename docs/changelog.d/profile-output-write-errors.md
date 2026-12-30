### Bug fixes

- Organization, employment, relationship and person profile commands that accept `--json` now also exit with an error when their text output cannot be written, for example to a full disk. Some of them exited successfully before.

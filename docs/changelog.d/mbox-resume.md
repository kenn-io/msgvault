### Bug fixes

- Resumed MBOX imports reread the file or every ZIP member and skip mail already archived, so replaced exports retain readable messages.
- If an earlier version's interrupted ZIP import is followed by a changed ZIP, rerun once with `--no-resume`.

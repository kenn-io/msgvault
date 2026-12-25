### Bug fixes

- Microsoft Graph mail sync now files a new email in the right folder when it was moved before msgvault first downloaded it. Previously it could stay under the folder it had left.
- IMAP sync no longer fails on every run because an email saved in two folders has a malformed `Message-ID` header, such as `<<a@x.example>>`, `<>`, or two IDs in one header. New mail still arrived, but msgvault couldn't save which folders emails were in or notice deletions. An email with two IDs also no longer gets mixed up with another email that uses the first one.
- `draft-reply` now works when the original email's `From` line is malformed, such as `Smith, Ann <ann@example.com>` without quotes. It replies to the last address in angle brackets on that line. A malformed `Reply-To` still stops the draft.
- On Linux, msgvault can now read and save `config.toml` from Settings and setup commands when the system lacks or blocks the `statx` call, as older kernels and some containers do.

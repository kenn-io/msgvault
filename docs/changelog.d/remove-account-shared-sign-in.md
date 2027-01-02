### Bug fixes

- Removing a Gmail account no longer signs out the Google calendars, contacts or Google Drive SMS backups that use the same Google sign-in. `remove-account` now keeps a sign-in while anything else uses it and says what does. Removing the last Google calendar of an account now also ends its Google access when nothing else needs it.

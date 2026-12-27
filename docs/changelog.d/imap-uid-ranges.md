### Bug fixes

- An IMAP server that names a very large range of messages in one reply no longer uses up the memory of the daemon. If a reply names more than 10 million messages in one folder, the sync skips the folder and logs a warning. Archived messages stay.

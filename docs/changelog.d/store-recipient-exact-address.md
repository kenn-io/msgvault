### Bug fixes

- Messages API searches with `to:`, `cc:`, or `bcc:` and a full email address now match only that mailbox, so `to:ann@example.org` no longer includes mail to `joann@example.org` and `-to:ann@example.org` no longer hides it.

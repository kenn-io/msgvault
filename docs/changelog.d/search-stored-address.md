### Bug fixes

- Searching by `from:`, `to:`, `cc:`, or `bcc:` now also matches the email address saved on a message when the person has no main email address. This helps with Chatwoot messages imported by earlier releases, and email-inbox messages from contacts first seen in another inbox. Messages with no saved address are still not found. Excluding the address, as in `-from:ann@example.org`, leaves matching messages out. Vector and hybrid search do this only for `from:`.

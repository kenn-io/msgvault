### Bug fixes

- Searching by `from:`, `to:`, `cc:`, or `bcc:` now also matches the email address saved on a message when the person has no main email address. This helps with Chatwoot messages imported by earlier releases, and email-inbox messages from contacts first seen in another inbox. Messages with no saved address are still not found. Excluding the address, as in `-from:ann@example.org`, leaves matching messages out. Vector and hybrid search do this only for `from:`.
- Keyword searches through the HTTP API for a domain, such as `to:@example.org`, `cc:@example.org`, or `bcc:@example.org`, now match only addresses ending in that text, as `from:` and the CLI already did. Previously, they also matched addresses such as `ann@example.org.uk`.

### Bug fixes

- Searching by `from:`, `to:`, `cc:`, or `bcc:` now finds messages from and to people archived without a main email address, such as Chatwoot customers who have both an email address and an international phone number. Excluding the address, as in `-from:ann@example.org`, now leaves those messages out. Vector and hybrid search do this only for `from:`.
- Keyword searches through the HTTP API for a domain, such as `to:@example.org`, `cc:@example.org`, or `bcc:@example.org`, now match only addresses ending in that text, as `from:` and the CLI already did. Previously, they also matched addresses such as `ann@example.org.uk`.

### Bug fixes

- Searching by `from:`, `to:`, `cc:`, or `bcc:` now finds messages from and to people archived without a main email address, such as Chatwoot customers who have both an email address and an international phone number. Excluding the address, as in `-from:ann@example.org`, now leaves those messages out. Vector and hybrid search do this only for `from:`.

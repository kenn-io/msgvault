### Bug fixes

- Following up on a message you sent now addresses its recipients instead of its `Reply-To` header.
- Reply and draft address parsing now reads unquoted `Last, First <addr>` names such as `Smith, Bob <bob@example.com>` as Bob.
- `draft get` now preserves quotes around local parts that need them, such as `"first, last"@example.com`.

### Upgrade notes

- Go programs that embed `pkg/archive` can no longer call these `Store` methods, which msgvault itself does not use: `CommitVCardResourceEnvelopeContext`, `RewriteVCardResourceSourceUIDContext`, `RetirePersonUIDAliasContext`, and `ResolveRetiredPersonUIDContext`. To find the person behind a retired UID, use `GetPersonByUIDContext`.

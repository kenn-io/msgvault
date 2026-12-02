### Upgrade notes

- Go API clients must now pass `ImportJobRequest.Account` as a `*string`; set either `Account` or `SourceID` when starting an import.

### Upgrade notes

- Go programs that embed `pkg/archive` can no longer call these `Store` methods, which msgvault itself does not use: `ListPersonDatesContext`, `ListPersonAddressesContext`, `ListPersonBriefEnrollmentsContext`, `FindPersonContactPointsContext`, `FindObservationsByAddressContext`, and `InsertPersonEnrichmentSuppressionsContext`. Read a person's dates and addresses with `GetPersonProfileContext`, or with `GetPersonProfileHistoryContext` if you also need superseded ones.

### New features

- Open loops can now list cited promises alongside unanswered questions when `[people.sweep.commitments]` is enabled and separately consented (`msgvault person provider consent --commitments --yes`). Each promise links to its exact source quote and supports owner decisions (`done`, `snooze`, `reopen`) in `msgvault loops` and `POST /api/v1/loops/commitments/{commitment_id}/decision`.

### New features

- Explicitly classify bounded mail batches into searchable advisory local kind labels, sending the provider only the sender's registrable domain, attachment MIME types, and subject and excerpt words from a built-in vocabulary of kind words (other words become `[other]`), separate consent, revocation, and retryable scan progress. Configure `mail.kind_classification`, then review `msgvault mail kind status` before consenting.

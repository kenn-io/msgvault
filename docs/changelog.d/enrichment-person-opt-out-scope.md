### Bug fixes

- Opting a person out of enrichment with `msgvault person enrichment suppress --person` now blocks lookups for that person and their known identifiers across every provider, including providers added or re-addressed later. You do not need to re-run it for person opt-outs or deleted people recorded before this update; msgvault checks those existing records across new providers automatically. Single-identifier opt-outs recorded with `--provider` still apply only to that provider.

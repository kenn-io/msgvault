### Bug fixes

- Keep an enrichment opt-out in force after the person's name, company, or email
  changes, or after a merge. Before, any new identifier could start a new lookup.
  Opt-outs recorded earlier cover changes made from now on once you run
  `person enrichment suppress --person` again.
- Apply a people provider's source and date limits to facts already extracted
  from the archive. Facts from other sources or dates were still sent.
- Revoking a people provider from the CLI now also stops the version the daemon
  is running, when the saved configuration has changed since it started.
- Ask OpenAI's Responses API not to store requests. It keeps them by default.

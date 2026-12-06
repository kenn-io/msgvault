### New features

- Scope `msgvault person directory` and `msgvault person search` to current employees of one organization with `--organization-id`. `person directory` also adds `--organization`, `--category`, `--contact-state`, and `--limit`.
- Organization search (`msgvault organization list --query` and the browser) now matches current saved organization names (aliases, former names, legal names, and abbreviations) in addition to canonical names.
- Add the `list_organizations` and `search_semantic_people` MCP tools, and add `organization_id` to `list_directory_people`.

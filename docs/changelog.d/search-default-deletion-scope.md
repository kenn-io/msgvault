### New features

- **Default source-deletion scope for CLI search.** Set `default_deletion_scope` (`active`, `deleted`, or `any`) under `[search]` in `config.toml` so `msgvault search` includes source-deleted messages in full-text mode without passing `--deletion-scope` each time; an explicit `--deletion-scope` wins, and vector and hybrid searches stay active-only.

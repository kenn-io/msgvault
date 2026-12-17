### New features

- Set `default_deletion_scope` under `[search]` in `config.toml` to `deleted` or `any` to make `msgvault search` include messages deleted from their source account without passing `--deletion-scope` each time. An explicit `--deletion-scope` still wins, and vector and hybrid searches stay active-only.

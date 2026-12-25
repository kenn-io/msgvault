### Bug fixes

- An explicit `[vector] enabled = false` in `config.toml` now keeps semantic search off at startup even when another app recorded a shared embedding server or built-in search choice for msgvault. Leaving `[vector] enabled` unset continues to follow the shared server automatically.

### Bug fixes

- An explicit `[vector] enabled = false` in `config.toml` now keeps semantic search off at startup even when another app recorded a shared embedding server or built-in search choice for msgvault. Leaving `[vector] enabled` unset continues to follow the shared server automatically. Older releases (through v0.29.0) could write `[vector] enabled = false` into `config.toml` on their own. If you didn't choose it and search by meaning stays off, remove that line or choose **Turn on** in Settings.

### New features

- Let owner MCP clients inspect configured people inference policy and, with `--allow-provider-writes`, select a checked and consented provider or disable inference. Disabling revokes active consent for the configured and running policies; an operator must grant it again before re-enabling a revoked policy.
- Add `omit_credential_status` to `GET /api/v1/settings/people-inference`. It skips credential checks, which can migrate legacy key files; profiles then report `credential_configured: false` with no `credential_revision`, which say nothing about keys.

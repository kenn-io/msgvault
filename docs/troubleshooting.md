---
title: Troubleshooting
description: Common issues and solutions.
---

## Windows path errors in config.toml

### "invalid escape" or "expected eight hexadecimal digits after '\U'"

TOML treats backslashes inside double-quoted strings as escape characters. A native Windows path like `"C:\Users\you\Downloads\client_secret.json"` triggers a parse error because TOML reads `\U` as a Unicode escape sequence and rejects `\D` as an invalid escape.

To fix this, use forward slashes or single-quoted strings in your config file:

```toml
# Option 1: forward slashes (recommended)
[oauth]
client_secrets = "C:/Users/you/Downloads/client_secret.json"

# Option 2: single-quoted string (backslashes are literal)
[oauth]
client_secrets = 'C:\Users\you\Downloads\client_secret.json'
```

See [Configuration: Windows paths](/docs/configuration/#windows-paths) for more detail.

## OAuth errors

### "Error 403: access_denied"

Your email isn't added as a test user. Go to **OAuth consent screen > Test users** and add your Gmail address. For Workspace accounts using a named OAuth app, add the test user in that org's Google Cloud project.

### "Access blocked: This app's request is invalid"

The Gmail scope isn't configured. Confirm that you added `gmail.modify` on the **Data Access** page and that Gmail API is enabled in your Google Cloud project.

### "Access blocked" or "app not approved" for Workspace accounts

Your Workspace organization restricts OAuth to apps created inside the org. Create a separate Google Cloud project inside the org and configure it as a named OAuth app. See [OAuth Setup: Google Workspace Accounts](/docs/guides/oauth-setup/#google-workspace-accounts).

### "redirect_uri_mismatch"

You selected the wrong application type. Make sure you choose **Desktop app** when creating OAuth credentials.

### "OAuth client is missing redirect_uris"

You created a "TVs and Limited Input devices" OAuth client, which doesn't work with Gmail because Google's device code flow does not support Gmail scopes. Create a new OAuth client with the **Desktop app** type instead.

### Gmail stopped syncing with "invalid_grant" or "expired or revoked"

Google no longer accepts the account's saved sign-in. In the Web UI, open **Sources** and select [**Reconnect**](/docs/web-ui/#reconnect-gmail). From a terminal on the server, run `msgvault add-account you@gmail.com --force`, adding `--readonly` for a read-only account.

### Read-only Gmail access

By default, `add-account` requests `gmail.readonly` and `gmail.modify`. To request read access only, pass `--readonly`:

```bash
msgvault add-account you@gmail.com --readonly
```

Sync, search, and the TUI all work with a read-only grant, while deletion does not (see below).

Restricting scopes on the **Data Access** page in the Google Cloud Console does not limit the grant for you. That page declares which scopes your app may ask for during verification review; it does not limit what the authorization server grants at request time. You also cannot decline a scope on the consent screen, because msgvault rejects any token that comes back with fewer scopes than it asked for. Changing what the client requests is the only approach that works, which is what `--readonly` does.

#### "already has Gmail write access"

```
you@gmail.com already has Gmail write access (https://www.googleapis.com/auth/gmail.modify)
```

`--readonly` cannot take away access an account already has. Re-authorizing does not revoke the previous grant (a refresh token issued beforehand keeps working with its original write scopes), and revoking applies to the whole grant, so revoking the old credential would invalidate the replacement too. You cannot narrow a grant in place, and `--force` is refused for the same reason.

To make the account read-only, remove its access and grant it again:

1. Revoke msgvault at [myaccount.google.com/permissions](https://myaccount.google.com/permissions).
2. Remove the token. With file storage, run `rm ~/.msgvault/tokens/you@gmail.com.json`; with command storage, delete its record from the configured store.
3. Run `msgvault add-account you@gmail.com --readonly`.

Because revoking clears every other Google scope for the account, re-run whichever commands granted them (`add-calendar` for Calendar, `add-synctech-sms-drive` for Drive). Archived mail is unaffected. To confirm the result, check the token's `scopes` array rather than the permissions page, which reports what msgvault is authorized to request.

The same refusal applies to an account holding the broad `https://mail.google.com/` scope, which msgvault grants when you escalate for permanent deletion.

The refusal also fires when the token is stored under a Gmail alias spelling of the address you typed (dots, `+suffix`, or `googlemail.com`). Google treats those as the same account, so setting up a second spelling read-only would leave the stored spelling's access in place. The error message names the stored spelling to use, or the full revoke-and-re-add procedure when both spellings hold tokens.

`msgvault remove-account` revokes the account's Google grant (best-effort) before deleting its token file, so removing an account and re-adding it with `--readonly` gives you a genuinely fresh, read-only grant. If something else still uses the same Google sign-in, such as Google Calendar, `remove-account` keeps the grant and tells you. In that case, follow the steps above instead.

#### "currently has read-only Gmail access"

A plain `add-account` run against a read-only account warns you before requesting write access again. Re-run with `--readonly` to keep the narrower grant. Running `add-account --readonly` against an account that is already read-only does nothing and reuses the existing token.

#### Narrowing on a headless server

The revoke-and-re-add procedure above works the same way on a headless server. Step 3 prints an authorization URL that you open from any browser, then waits for the callback on `localhost:8089`. Reach that callback with `curl` on the host, or forward the port with `ssh -L 8089:localhost:8089 user@server`. See [Headless Server Issues](#headless-server-issues).

#### Deletion on a read-only account

Staged deletions need write access that a read-only account does not have, so `delete-staged` offers to re-authorize:

- **Trash.** The default mode needs `gmail.modify`, or the broader `https://mail.google.com/` if the account already holds it.
- **Permanent.** `--permanent` needs `https://mail.google.com/`, because `gmail.modify` does not cover batch deletion.

Declining the prompt leaves both the token and the staged batch untouched. Accepting it widens the grant, so decline the prompt if you want to keep the account read-only.

### General OAuth issues

For token-file storage:

1. Remove old tokens: `rm ~/.msgvault/tokens/you@gmail.com.json`.
2. Re-add the account: `msgvault add-account you@gmail.com`.
3. Revoke and retry at [myaccount.google.com/permissions](https://myaccount.google.com/permissions).

## Headless Server Issues

### "No browser available"

The standard OAuth flow requires a browser. With token-file storage, use the copy-token workflow:

1. Authorize on a machine with a browser: `msgvault add-account you@gmail.com`.
2. Copy the token file to your server: `scp ~/.msgvault/tokens/you@gmail.com.json user@server:~/.msgvault/tokens/`.
3. Register the account on the server: `msgvault add-account you@gmail.com`.

Run `msgvault add-account you@gmail.com --headless` to print detailed instructions with the exact paths for your configuration.

For command storage, follow [credential configuration](https://github.com/kenn-io/msgvault/blob/main/docs/configuration.md#command-backed-google-credentials-and-tokens) and [export-token](https://github.com/kenn-io/msgvault/blob/main/docs/cli-reference.md#export-token). Use `--upload-only` for Calendar-only tokens, then register with `add-calendar` on the server.

### Token copied but "account not found"

After copying the token, run `msgvault add-account you@gmail.com` on the headless server to register the account in the database. This command detects the existing token and registers the account without opening a browser.

## Remote deployment issues

### `export-token` says HTTPS is required

`msgvault export-token` enforces HTTPS by default. Most deployments use Tailscale or a home LAN where HTTP is fine, so pass `--allow-insecure`:

```bash
msgvault export-token you@gmail.com --to http://nas-ip:8080 --api-key KEY --allow-insecure
```

To avoid passing the flag every time, run `msgvault setup` with a remote server URL that starts with `http://` (it sets `allow_insecure = true` in your local config automatically), or add it manually:

```toml
[remote]
allow_insecure = true
```

### `export-token` returns 401/Forbidden

1. Verify that your remote server has an `api_key` in `[server]`.
2. Confirm that `MSGVAULT_REMOTE_API_KEY` or `--api-key` matches that value.
3. Confirm that the remote endpoint is reachable from your local machine.

### Remote command behaves unexpectedly

Remote-aware CLI commands use `[remote].url` automatically when it is set. This includes `sync`, `sync-full`, `verify`, `search`, `query`, `show-message`, `stats`, aggregate list commands, identity commands, collection commands, attachment exports, `update-account`, `repair-encoding`, `rebuild-fts`, `build-cache`, `cache-stats`, and `tui`.

To make an archive-access CLI command talk to the local background daemon instead of the configured remote, pass `--local`:

```bash
msgvault list-accounts --local
msgvault rebuild-fts --local
```

## Docker container issues

### Container won't start

Check the container logs first:

```bash
docker logs msgvault
```

Common causes:

- Missing `config.toml` with `[oauth] client_secrets`, `[server] bind_addr = "0.0.0.0"`, and `api_key`.
- Port 8080 is already in use. Change `api_port` in config or the port mapping in `docker-compose.yml`.
- Missing `MSGVAULT_UID` or `MSGVAULT_GID` in the `.env` file next to `docker-compose.yml` (see [Deploy to the remote host](/docs/guides/remote-deployment/#2-deploy-to-the-remote-host)).
- Volume mount permissions. The account in `.env` must own the data folder (see [Wrong owner on the data folder](#wrong-owner-on-the-data-folder)).

### Wrong owner on the data folder

The container logs `/data is not owned by current user` or `permission denied` when its user does not own the data folder and the files in it.

- If `docker-compose.yml` has `user: root`, follow [Move an older bundle off root](/docs/guides/remote-deployment/#move-an-older-bundle-off-root).
- Otherwise, run `sudo chown -R "$(id -u):$(id -g)" .` in the bundle folder from the account in `.env`, then `docker-compose up -d`.

### Scheduled sync not running

1. Verify that your accounts are configured in `config.toml`:
   ```toml
   [[accounts]]
   email = "you@gmail.com"
   schedule = "0 2 * * *"
   enabled = true
   ```

2. Verify that the token exists, from the directory that holds `docker-compose.yml`:
   ```bash
   ls -la tokens/
   ```

3. Check scheduler status:
   ```bash
   curl -H "X-API-Key: KEY" http://localhost:8080/api/v1/scheduler/status
   ```

4. For Gmail, run the initial full sync before relying on its incremental schedule. Run `sync-full` through the container's CLI; it connects to the running daemon over HTTP and streams progress back to your terminal:
   ```bash
   docker exec msgvault msgvault sync-full you@gmail.com
   ```

   Discord does not require a separate initial manual sync, because its first scheduled run backfills history and checkpoints progress. Register the guild with `add-discord` first, and use its exact guild ID (not its display name) as the `[[accounts]].email` value.

5. Check for repeated failures: once a scheduled source fails three or more syncs in a row, `/health` reports `"status": "degraded"`, `msgvault daemon status` prints the failing source and its last error, and Sources shows how long it has been failing. Sources that cannot be scheduled (re-anchor required, excluded by config, or omitted from an allowlist) report `"status": "needs_attention"` with recovery commands instead of keeping health `degraded`. Set `[sync] alert_command` to run a notification command on failure and recovery transitions; see [Sync failure alerts](/docs/configuration/#sync-failure-alerts).

### "No source found for email"

The account isn't registered in the database. Re-export the token from your local machine:

```bash
msgvault export-token you@gmail.com --to http://nas-ip:8080 --api-key KEY --allow-insecure
```

This uploads the token and registers the account. If the token file already exists on the server, register it directly:

```bash
docker exec msgvault msgvault add-account you@gmail.com
```

## Rate limiting

If you hit Gmail API rate limits during large syncs, the sync error names
the refusal, for example `quota exceeded (403): rateLimitExceeded; Quota
exceeded for quota metric 'Total Query Cost' and limit 'Units per minute per
user'`. The Gmail client waits out each quota pause and retries up to five
times. This applies to profile, labels, history, message listings, and raw
downloads; draft writes are not replayed. Caller cancellation or an earlier
deadline stops the wait. A failed full sync resumes from its checkpoint.

To work around rate limits:

1. Reduce [`rate_limit_qps`](configuration.md#sync) in config (default: `5`).
   The local budget can exceed your project's Gmail quota. Lowering this
   setting also slows Teams imports.
2. Use `--limit` during initial testing.
3. Wait and retry, since rate limits reset over time.

## Database corruption

Do not delete a corrupt database. An archive can contain local imports and
provider-deleted messages that a new sync cannot recover.

1. Stop the daemon with `msgvault daemon stop` or stop its Docker or systemd
   service.
2. Preserve the complete data directory, including the database, WAL and SHM
   files, attachments, configuration, and tokens.
3. Restore a verified snapshot into an empty directory. Follow
   [Restoring to a New Machine](/docs/usage/backup/#restoring-to-a-new-machine);
   the same empty-target rule applies on the original machine.

If no verified backup exists, keep the damaged directory unchanged and ask for
recovery help before initializing another archive. Re-syncing is a
reconstruction option only when every source record is still available upstream.

## Interrupted syncs

Run the same sync command again to resume from the last checkpoint:

```bash
msgvault sync-full you@gmail.com --after 2024-01-01 --before 2024-02-01
```

To force a fresh start:

```bash
msgvault sync-full you@gmail.com --noresume
```

## CGO and build errors

If you see errors about a missing C compiler, install one for your platform:

- **macOS.** Install Xcode Command Line Tools: `xcode-select --install`
- **Linux.** Install GCC: `apt install gcc` or `dnf install gcc`

CGO is required for `mattn/go-sqlite3` (FTS5 support).

If the build reaches the cgo step and fails with `fatal error: sqlite3.h: No
such file or directory` (from `asg017/sqlite-vec-go-bindings`), install the
SQLite development headers that the default `sqlite_vec` build needs:

- **Debian/Ubuntu.** `sudo apt install -y libsqlite3-dev`
- **Fedora/RHEL.** `sudo dnf install -y sqlite-devel`

## TUI shows no data

If the TUI launches but shows no data:

1. Verify that sync completed: `msgvault stats`.
2. Rebuild the Parquet cache: `msgvault build-cache --full-rebuild`.
3. Check the in-TUI account filter in the title bar: press `A` to open the account selector and switch to **All Accounts**.

## Web UI and API server issues

### "bind address is not loopback and no api_key is set"

You set `bind_addr` to a non-loopback address (for example, `0.0.0.0`) without configuring an API key. Either add an `api_key` to your `[server]` config, or set `allow_insecure = true` if you understand the security implications. See [Web UI & API Server: Security Model](/docs/api-server/#security-model).

### The UI reports a missing, stale, or unavailable analytical cache

Run `msgvault build-cache --full-rebuild`, then restart a daemon that was already running. In auto mode, Messages serves live archive rows during a full rebuild. If no usable cache is produced, those rows stay available with recovery steps. The Messages notice names operations that still need the cache. Other cache-dependent views show their cache state and recovery steps. See [Web UI: Cache states](/docs/web-ui/#cache-states) and [Configuration: analytics](/docs/configuration/#analytics).

### The UI warns that the session cookie is not secure

The browser reached a remote daemon over plain HTTP. Prefer HTTPS at a reverse
proxy and configure that proxy in `server.trusted_proxies`. Do not trust a whole
client network merely to suppress the warning. See [Web UI: Remote access and
HTTPS](/docs/web-ui/#remote-access-and-https).

### CLI refuses an older remote or supervised daemon

The CLI requires a daemon whose API schema is at least the CLI's own version. A local background daemon with default settings restarts automatically on upgrade; for a `[remote]` server, `--agent-url` daemon, or a local daemon with `[server] daemon_auto_restart = "never"`, upgrade and restart the daemon before or together with the CLI.

### Archive upgrade holds writes or pauses CardDAV

After upgrading, the daemon opens its HTTP server and serves `/health` and saved messages while pending archive upgrades finish in the background. Mutating commands wait on `"archive upgrade"`, and CardDAV sync and mutations pause with HTTP 503 (`carddav_paused_for_upgrade`) until the upgrade finishes. If an upgrade fails, check `msgvault logs`; the daemon retries once a minute.

### Windows token lock permission errors after saving a credential

Earlier releases stripped inherited permissions from sibling `.json.lock` files in the Windows token directory when saving a provider credential, server API key, or default CardDAV login. Re-saving any of those credentials on a current release restores an inheritable owner-only ACL on the token directory and its lock files.

### Diagnosing missing messages or FTS drift

- Compare live Gmail message IDs against an archived Gmail source without syncing: [`msgvault diagnose-gmail-inventory --source-id <id>`](/docs/cli-reference/#diagnose-gmail-inventory).
- Check stored full-text search documents against archived messages on SQLite or PostgreSQL without printing message content: [`msgvault doctor fts`](/docs/cli-reference/#doctor-fts).

### Port already in use

Another process is using the configured port. Stop the other process, or change `api_port` in your `[server]` config:

```toml
[server]
api_port = 9090
```

### HTTP 429 Too Many Requests

The API enforces two general rate limits by default:

- **Signed-in callers** (owner API key, remote client key, agent grant, or
  browser session): 100 requests per second with a burst of 200 per credential
  (`auth_rate_limit_rps` / `auth_rate_limit_burst`; set
  `auth_rate_limit_rps = 0` to disable).
- **Callers without a valid key** (unauthenticated, failed-auth, non-loopback
  keyless, and session-login requests): 10 requests per second with a burst of
  20 per client IP (`rate_limit_rps` / `rate_limit_burst`).

Trusted loopback requests (keyless loopback, or loopback with a valid owner
key, remote client key, or browser session cookie) and credential-free loopback
daemon discovery (`GET /api/ping`, `GET /api/daemon/identity`) skip the general
limiter; loopback requests with a missing or wrong credential and session
logins still hit the per-IP limit. See
[Web UI & API Server: Rate Limiting](/docs/api-server/#rate-limiting). Some
expensive endpoints have tighter limits. If you receive 429, space out requests
and follow the `Retry-After` header.

## Use logs for troubleshooting

To capture detailed diagnostics, enable file logging in your `config.toml`:

```toml
[log]
enabled = true
```

Then reproduce the issue. Each run gets a unique correlation ID (`run_id`) so you can isolate its log lines:

```bash
# View today's log
msgvault logs

# Follow live while reproducing an issue
msgvault logs -f

# Filter to a specific run
msgvault logs --run-id <id>

# Show only errors
msgvault logs --level error
```

`msgvault logs` reads from the selected daemon. If `[remote].url` is configured, it shows the remote daemon's logs; otherwise it starts or contacts the local daemon.

For one-off debugging without changing config, pass `--log-file`:

```bash
msgvault sync --log-file /tmp/debug.log --log-level debug
```

To trace slow SQL queries, lower the threshold or enable full SQL tracing:

```bash
# Log queries slower than 50ms
msgvault tui --log-sql-slow-ms 50

# Log every SQL query (verbose)
msgvault tui --log-sql
```

Log files are stored in `<data_dir>/logs/` by default. Run `msgvault logs --path` to print the selected daemon's directory. See [Configuration: Log](/docs/configuration/#log) for all options.

## Get help

Ask for help on the [msgvault Discord server](https://discord.gg/fDnmxB8Wkq) or [open an issue on GitHub](https://github.com/kenn-io/msgvault/issues). Include `msgvault version --json` output when filing a bug report.

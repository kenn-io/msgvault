---
last_edited: "2026-12-29"
title: External credential providers
description: Obtain remote API tokens, scoped read access, or source credentials through a trusted local helper.
---

Use `go.kenn.io/msgvault/pkg/credentialprovider` when your application needs to
ask a trusted local executable for access to a hosted message MCP endpoint or a
hosted archive's HTTP API. Your application does not need an archive-owner token
or its own login flow. For CLI and MCP access, choose a [remote API token](#supply-a-remote-api-token)
or a [delegated read credential](#read-a-remote-through-a-helper). The same
package also lets msgvault ask a helper for a credential to read a mail source
through an external endpoint; see
[Read a source through a helper](#read-a-source-through-a-helper).

This package provides the exchange and validation contract. It does not add a
credential issuer to `msgvault serve` or configure the MCP listener. The hosting
service still owns approval, issuance, revocation, and scoped reads, and its
access checks remain authoritative.

## Configure a helper

Your application owns the configuration and saved operation identities. Read the
helper command and its arguments from trusted local configuration, for example:

```json
{
  "endpoint": "https://archive.example.org/messages/mcp",
  "credential_provider": {
    "command": "example-credential-provider",
    "args": ["--connection", "personal-archive"]
  }
}
```

Pass that executable and argument list to `Exchange(ctx, argv, request)`. The
package runs the helper directly without a shell. The helper inherits your
application's environment and runs as trusted code under the same
operating-system user, not in a sandbox. Never accept a helper command from a
message, a remote response, or repository content. If a provider-backed
connection fails, do not fall back to an owner token.

The helper receives one JSON document on stdin, reads it with `DecodeRequest`,
and writes its decision with `WriteResponse`. Each document is capped at 16 KiB,
including whitespace; it carries operation metadata, not message content. An
exchange lasts at most 60 seconds, or until your context deadline if that is
shorter. Canceling the context stops the helper and its child processes. Stderr
is discarded.

Exit with `0` for any valid decision, including a denial. Exit with `2` for
invalid input before performing a remote operation, and exit with `1` for other
failures. On a nonzero exit, the client discards all stdout. Returned errors
omit helper output and parser details so a credential cannot appear in a
diagnostic.

## Supply a remote API token

When a [remote](../configuration.md#remote) has no `delegation` table, you can
use `credential_provider` to supply a short-lived token for any API call the
server permits. The CLI, TUI, and `msgvault mcp` all use the same protocol. This
setting applies to msgvault's outgoing connection to the daemon; an HTTP MCP
listener still uses [its own inbound authentication](../cli-reference.md#mcp).

```toml
[remote]
url = "https://mail.example.test"
credential_provider = ["example-credential-helper", "--account", "work"]
```

msgvault runs the command directly and writes one JSON object to stdin.
The endpoint is the configured base URL, including any mount path.

```json
{"version":1,"endpoint":"https://mail.example.test"}
```

Check that the endpoint is one your helper serves. On success, write one
JSON object to stdout and exit with status 0.

```json
{"version":1,"token":"synthetic-example-token","expires_at":"2030-01-02T15:04:05Z"}
```

Return the token without a `Bearer` prefix; only `expires_at` is optional, and
when you include it, format it as an absolute RFC 3339 timestamp. The call fails
on unknown, duplicate, or null fields, additional documents, invalid tokens, or
expired credentials. The same 60-second and 16 KiB limits apply, and your helper
is responsible for fetching a fresh token each time it runs.

msgvault sends `Authorization: Bearer <token>` only to the configured origin and
refuses redirects. Each client caches its token in memory, and concurrent
requests share a single refresh. The client renews a token 30 seconds before it
expires, or halfway through its lifetime for tokens lasting less than a minute.
Both wall and monotonic elapsed time count against that lifetime, including the
time spent running the helper. If you omit `expires_at`, the client keeps the
token until a 401 response or process exit.

A 401 retires only the credential used for that request. The caller receives
the error and the next request asks for a fresh credential. msgvault never
replays the failed request or falls back to a saved API key. This profile
does not write a journal. Adding a `delegation` table selects the scoped
[HTTP read protocol](#read-a-remote-through-a-helper) instead.

## Request exactly the approved access

Save the complete request before you call the helper:

```json
{
  "version": 1,
  "operation": "authorize",
  "request_id": "11111111-1111-4111-8111-111111111111",
  "endpoint": "https://archive.example.org/messages/mcp",
  "archive_id": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "client_id": "22222222-2222-4222-8222-222222222222",
  "delegation_id": "33333333-3333-4333-8333-333333333333",
  "source_ids": ["17", "9007199254740993"],
  "tools": ["get_message", "get_stats"]
}
```

`endpoint` must be an exact HTTPS URL, including its mount path, with no user
information, query, or fragment. `archive_id` is the native archive UID, treated
as an opaque string. `client_id` and `delegation_id` are UUIDs that identify the
approved installation and permission record. Holding those UUIDs does not
authenticate a caller, and the helper must independently establish current
authority.

`source_ids` holds positive `int64` values written as ascending, unique decimal
strings; empty scopes and wildcards are invalid. `tools` is an explicit,
duplicate-free subset of `get_message`, `list_messages`, `list_thread`,
`search_metadata`, `search_message_bodies`, and `get_stats`. New upstream tools
do not join an existing approval. This profile excludes attachment bytes and the
native HTTP API, which has its own profile below.

## Accept a credential

A first success echoes `version`, `operation`, `request_id`, and all six scope
fields exactly, and adds these fields:

```json
{
  "status": "ready",
  "credential_id": "44444444-4444-4444-8444-444444444444",
  "credential_generation": 1,
  "issued_at": "2026-10-24T15:00:00Z",
  "expires_at": "2026-10-24T15:05:00Z",
  "credential": {"type": "bearer", "token": "synthetic-example-token"}
}
```

This fragment shows the added fields using a synthetic token; the hosting
service chooses its own token format and lifetime.
`DecodeResponse(reader, request)` validates a full response before your code forwards or uses it,
rejecting unknown fields, duplicate JSON keys, null fields, extra JSON
documents, and mismatched targets or scope. A refusal must not include scope or
credentials.

Keep credentials in process memory only. Never log a credential-bearing response
or store it in configuration or an operation journal. Send a credential only to
the exact validated endpoint, with redirects disabled. Check the credential
before every MCP request, including requests sent during a long agent turn.
Calculate its remaining lifetime from `expires_at - issued_at`, subtracting
monotonic elapsed time since the helper started. Do not compare server expiry
against your client's wall clock, and do not restart the clock when replaying
metadata. After system suspension or an uncertain timer, obtain fresh authority
before sending another request.

## Renew and recover an interrupted exchange

Save each new request before calling the helper. If an exchange fails and its
outcome is unknown, do not retry with a different identity; the failed exchange
may have committed remotely.

| Operation | Required fields in addition to the original scope | Result |
| --- | --- | --- |
| `authorize` | New `request_id`; no predecessor fields | First success is `ready`; exact replay is `already_issued`. |
| `renew` or `replace` | New `request_id`, `previous_request_id`, `credential_id`, `expected_generation` | First success is `ready` with a different credential ID and higher generation; exact replay is `replacement_required`. |
| `release` | New `request_id`, `authorization_request_id` naming the original authorize | `released` after the service ends that authorization and its successors. |

`already_issued` and `replacement_required` echo the same scope and credential
metadata as a success, never a secret. If your client already holds a matching
cached credential, it can keep using it on `already_issued` without extending
its lifetime. Otherwise, save and send `replace` using the returned ID and
generation. A client restart follows the same path. Renewal and replacement
require current authority; holding a token alone is not enough.

Serialize exchanges for each client installation. Treat a generation conflict as
an explicit refusal rather than guessing a new generation. Keep a pending
release across failures, stop using its credential, and do not report success
until the helper returns `released`. A release before authorize must remain
terminal in the provider. Your application and the hosting service are
responsible for these rules; this package does not implement a database.

Refusals carry only the request's `version`, `operation`, and `request_id`, plus
one of these status and reason pairs. Clients translate the codes into their own
text.

| Status | Reason |
| --- | --- |
| `sign_in_required` | `no_current_sign_in` |
| `approval_required` | `delegation_approval_required` |
| `denied` | `delegation_inactive`, `delegation_expired` |
| `conflict` | `request_mismatch`, `generation_changed`, `binding_ended` |
| `unavailable` | `authority_unavailable` |

`released` carries only the request envelope and status, with no reason, scope,
or credential. Missing and inaccessible approvals both return
`approval_required`. No helper decision grants more access than the service's
current permission checks allow.

## Read a remote through a helper

The HTTP read profile requests access to a hosted archive's msgvault HTTP API.
Requests use `operations` in place of `tools`, and every other field, status,
and rule from the MCP profile stays the same. A scope names either `tools` or
`operations`, never both.

```json
{
  "version": 1,
  "operation": "authorize",
  "request_id": "11111111-1111-4111-8111-111111111111",
  "endpoint": "https://archive.example.org/messages",
  "archive_id": "archive-a",
  "client_id": "22222222-2222-4222-8222-222222222222",
  "delegation_id": "33333333-3333-4333-8333-333333333333",
  "source_ids": ["17", "23"],
  "operations": ["getHealth", "listCLIAccounts", "getCLIStats", "searchCLI", "getCLIMessage", "getCLIMessageThread", "exportCLIMessages"]
}
```

`endpoint` is the archive's base URL, which prefixes every API path the client
calls. `operations` is a duplicate-free subset of the operation IDs returned by
`ReadOperations()`, shown in full above: the health probe and the operations
backing `list-accounts`, `stats`, `search`, `show-message`, `show-thread`, and
`export-messages`. The hosting service must admit only the operations named in a
credential and only within its sources. New msgvault operations do not join an
existing approval.

The CLI requests every read operation for the remote's configured
[delegation](../configuration.md#credential-helper). It sends the bearer token
as `Authorization: Bearer` to that endpoint only and does not follow redirects.
Before starting the helper, the CLI saves the request, never a credential, to a
journal under the msgvault home directory and holds a lock on it, so commands
exchange one at a time.

- If a command ends while the helper is running, the request remains saved and
  the next command replays it exactly.
- Each command starts without a bearer token in memory, so after the first
  command it sends `replace` naming the newest credential. An `already_issued`
  or `replacement_required` replay is followed by one `replace`.
- A bearer token is renewed with `renew` 30 seconds before expiry, or halfway
  through its lifetime if it lasts less than a minute.
- A refusal ends the request. After a `conflict`, the next command sends a new
  `authorize` instead of guessing a generation.

## Read a source through a helper

The inbound profile works in the opposite direction: msgvault asks a helper for
a bearer credential to read one mail account through an external endpoint, such
as a read-only proxy that holds the provider's tokens. The process contract is
the same as above: `ExchangeInbound(ctx, argv, request)` runs `argv` without a
shell, the helper reads with `DecodeInboundRequest` and writes with
`WriteInboundResponse`, and the size limit, time limit, and exit codes do not
change.

```json
{
  "version": 1,
  "operation": "authorize",
  "request_id": "11111111-1111-4111-8111-111111111111",
  "endpoint": "https://proxy.example.org/gmail/v1",
  "source_type": "gmail",
  "account": "alice@example.com"
}
```

- `endpoint` is the exact URL that receives the credential. It must be HTTPS, or
  HTTP on a loopback host, with no user information, query, or fragment.
- `source_type` is the msgvault source type: `gmail` or `msmail`.
- `account` is the source identifier, treated as an opaque string with no
  whitespace or control characters.

A first success echoes the envelope and all three scope fields, and adds the
same `status`, `credential_id`, `credential_generation`, `issued_at`,
`expires_at`, and bearer `credential` fields as the MCP profile.
`DecodeInboundResponse` applies the same strict validation.

| Operation | Required fields in addition to the scope | Result |
| --- | --- | --- |
| `authorize` | New `request_id`; no predecessor fields | `ready` |
| `renew` | New `request_id`, `previous_request_id`, `credential_id`, `expected_generation` | `ready` with a different credential ID and higher generation |

This profile has no replay, replace, or release. msgvault keeps inbound
credentials in memory only and does not journal requests: after a restart or a
refusal, it sends a new `authorize`. Your helper must answer each request on its
own and must not require an exact replay. Any credential issued for a response
that msgvault never reads goes unused until it expires.

`InboundSource` is the client msgvault uses for one account. It serializes
exchanges, reuses the held credential until 30 seconds before expiry, or halfway
through its lifetime if shorter, and tracks elapsed time on both the monotonic
and wall clocks so a host that slept renews before its next request.

- If a credential's usable lifetime ends during its own exchange, `InboundSource`
  does not return it; the call fails with `ErrCredentialExpired` and the next
  call renews.
- When the endpoint rejects a credential, `Renew` sends one `renew`. The
  rejected credential is never returned again, even if that renewal fails or is
  canceled. Callers holding an already-replaced credential receive its successor
  without another exchange.
- A canceled caller stops waiting for another caller's exchange and never
  receives a credential.

Refusals contain only the envelope and one of these status and reason pairs:

| Status | Reason |
| --- | --- |
| `sign_in_required` | `no_current_sign_in` |
| `approval_required` | `account_approval_required` |
| `conflict` | `generation_changed` |
| `unavailable` | `authority_unavailable` |

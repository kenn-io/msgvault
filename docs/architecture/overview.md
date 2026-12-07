---
last_edited: "2026-11-11"
title: Architecture Overview
description: How msgvault captures communications, preserves the archive, and serves people, search, and automation.
---

msgvault keeps communications and curated relationships in an archive you
operate. The daemon owns archive access and background work. The browser,
terminal, CLI, HTTP clients, and MCP tools use that daemon to read and maintain
the same data.

SQLite is the default database. Attachments live beside it as files or packed
blobs. Search and analytics use indexes derived from the archive. Optional
model processing adds semantic search, document extraction, and profile
inference without making a model provider the system of record.

## What works today

- Provider sync and local imports share message, conversation, participant,
  attachment, and source records.
- A people layer connects observed identifiers to durable curated profiles,
  organizations, employment, relationships, and contact activity.
- Keyword search and analytics read archived data. Optional processing uses
  separately configured embedding, extraction, inference, or enrichment services.
- The daemon serves the Web UI and versioned HTTP API, schedules work, and
  coordinates mutations. CLI, TUI, and MCP clients can use a local or remote daemon.
- SQLite archives have Parquet analytics, packed attachment storage, and
  verifiable backup repositories.

The daemon also serves [native MCP endpoints](../usage/chat.md#native-daemon-endpoints).

## Current boundaries

- Source APIs and export formats determine which history and media can be
  captured. An archived message does not imply that every attachment downloaded.
- PostgreSQL is opt-in for new archives. It has no built-in SQLite migration
  command and does not serve every cache-backed analytical view. See
  [PostgreSQL scope](postgresql.md#current-scope).
- Optional processing may contact external services. Consent and configuration
  are specific to each feature; ordinary keyword search needs neither.
- Profile briefs currently summarize supported chat and text inputs only.
  They do not cover email, meeting transcripts, documents, or the user's replies.

## Data flow

```mermaid
flowchart TD
    Sources[Provider APIs and local exports] --> Ingest[Sync and import workers]
    Clients[Web UI, TUI, CLI, HTTP and MCP clients] --> Daemon[Daemon API and scheduler]
    Daemon --> Ingest
    Ingest --> Archive[Archive database and attachment store]
    Daemon --> People[People curation and contact sync]
    People --> Archive
    Archive --> Indexes[Keyword, analytics and optional search indexes]
    Daemon --> Indexes
    Archive --> Optional[Opt-in extraction, embeddings and profile processing]
    Optional --> Providers[Configured local or hosted providers]
    Optional --> Indexes
    Optional --> Archive
```

Sync stores source identifiers, checkpoints, and raw evidence alongside parsed
records. Attachments are addressed by their SHA-256 content hash so occurrences
can share the same stored bytes. Repeated imports and syncs use source identity
to update or skip records according to that provider's rules.

Gmail sync commits a message's raw MIME together with a record of the files it
still has to save. It then writes the attachment and remote-image files,
records them against the message, and only then marks the work done. The
database and the filesystem cannot commit together, so a sync that stops
partway leaves that record behind for a later sync to finish. The
[Gmail durability protocol](storage.md#gmail-durability-protocol) covers who
owns each step, how sync picks work to retry, what cancellation interrupts,
and what a completed run does not prove.

Meeting providers use the shared meeting archiver to write messages, raw
evidence, search text, and meeting projections. Pocket discovers and reconciles
recordings through REST, verifies the personal account through MCP, and binds
each source to the authenticated email and stable user ID. Its recoverable
attempt state rotates detail fetches across limited and failed runs. See the
[meeting workflow](../usage/meetings.md#pocket) for the content contract and limits.

In newer `main` builds, conversation policy classifies the entire archive before
search, analytics and vector consumers start. Store transactions change a room's
tier and invalidate derived state together. A minute loop in the daemon expires
quiet rooms, reloads validated settings and retries native vector cleanup,
including when generation is disabled. A policy lock keeps vector and cache
publication from racing a tier change, so stale in-flight work is rejected and a
cache built under an older policy revision is never served. See
[conversation archive tiers](../configuration.md#conversation-archive-tiers).

On SQLite, analytics exports message metadata to Parquet. DuckDB queries those
files for grouping and drill-down without scanning message bodies. FTS5 indexes
message text for keyword search. Semantic search stores vectors in a separate
SQLite index; PostgreSQL uses its own full-text search and optional pgvector.
See [storage](storage.md) and [search ranking](search-ranking.md).

Opt-in [calendar control](../usage/calendar.md#control-events) runs
through the daemon's serialized mutation gate. The daemon verifies source policy,
delegated grants, OAuth scope, and live calendar access before sending a provider
write. Successful changes use calendar sync's Store persistence path immediately,
without advancing sync cursors. Remote completion and archive completion are
reported separately so clients can reconcile a partial failure.

## Responsibilities

| Component | Owns | Main source locations |
|---|---|---|
| Daemon and scheduler | Database lifecycle, request routing, mutation coordination, scheduled jobs, and operation history | `cmd/msgvault/cmd/serve*`, `internal/api`, `internal/scheduler`, `internal/operations` |
| Clients | Interaction, output formatting, and requests to the selected daemon | `web`, `internal/tui`, `internal/mcp`, `internal/daemonclient`, `cmd/msgvault/cmd` |
| Ingestion | Source authorization, provider mapping, imports, checkpoints, and retry behavior | Provider packages in `internal/`, `internal/importer`, `internal/meetingarchive` |
| Store | Archive schema, transactions, messages, provenance, profiles, and durable job state | `internal/store`, `internal/sqldialect` |
| Attachment storage | Shared bytes, streaming reads, media policies, and packed/loose layouts | `internal/attachmentstore`, `internal/attachmentpolicy`, shared pack engine |
| Search and analytics | Search parsing, query engines, caches, vector generations, and Docbank document search | `internal/search`, `internal/query`, `internal/vector`, `internal/docbankmedia` |
| People | Observed identity links, curated facts, profiles, activity, consented maintenance, and contact sync | `internal/identityindex`, `internal/personfacts`, `internal/activity`, `internal/peoplesweep`, `internal/personenrichment`, `internal/carddav` |
| Preservation and removal | Backups, duplicate handling, deletion manifests, and explicit execution | `internal/backupapp`, `internal/dedup`, `internal/deletion` |

## Rules that matter across components

### The daemon coordinates archive mutations

Archive-access CLI commands discover or start the local daemon unless a remote
is configured. For ordinary archive commands, `--local` selects the local daemon;
it does not make the CLI open SQLite directly. Mutating jobs wait for the daemon's
writer coordination instead of competing through independent foreground database
connections. Some offline recovery commands require the daemon to be stopped. The
offline `migrate` command applies the candidate binary's main archive schema
migrations directly; `schema-version --database` reads its completion marker
without migrations or daemon startup. See the [CLI contracts](../cli-reference.md#schema-version). The
[daemon guide](../guides/daemon-migration.md) owns those lifecycle rules.

### The daemon starts and stops in a defined order

The daemon is assembled from components that declare what they need. A
component starts after everything it depends on, and stops before it. The
order is:

1. Read the configuration and reject settings the daemon cannot run with.
2. Bind the API port, then take ownership of the archive.
3. Open the archive and build the components that serve requests.
4. Serve the API and report the daemon as started.
5. Start background work: deferred archive upgrade steps, analytics and vector
   index preparation, schedulers, heartbeats, and webhook delivery.

Background work never delays the first response. A request that needs a part
still being prepared gets a structured `503` that names what is not ready.
Authenticated health lists each background task and its state, including a
task that waits for another and why. A task that fails stops the daemon with
an error that names it.

A stopping daemon has one deadline of 60 seconds, counted from the stop
request. In order, the daemon:

1. Refuses new archive operations and cancels everything it runs: background
   work, scheduled jobs, and an archive operation a client requested, such as
   an import, a sync, or a deletion run. A cancelled run saves its progress,
   and running the same command again continues it.
2. Gives a read request in flight 10 seconds to finish. It then ends every
   request still running and breaks its connection, so a client that has
   stopped reading or sending cannot hold the stop.
3. Waits for every background task to return.
4. Closes the analytics engines, the archive, and releases ownership.

After 10 seconds the daemon prints what it is still waiting for. A step that
passes the deadline is named in the error, and no later step runs. The archive
then stays open and owned until the process exits, so nothing is closed under
work that may still be using it. The error says so, and that the archive is
released when the process exits. `msgvault daemon stop` waits 15 seconds past
the deadline before it ends the process.

### Archive records and derived indexes have different lifetimes

The database and attachment bytes preserve source content and user curation.
Parquet caches and semantic indexes are derived and can be rebuilt. A cache
failure does not erase archived messages. Index generations track which
embedding model, policy, and scope produced vectors; incompatible generations
report stale state rather than silently serving a different search mode.

During startup, the API becomes reachable before analytics maintenance finishes.
With the automatic analytics engine, eligible queries can use live SQL until
DuckDB is ready. Cache-dependent routes can return a structured `503` with
readiness information. An explicitly selected DuckDB engine waits for its
required cache. See [API readiness](../api-server.md).

### Observed evidence and curated profiles remain distinct

A participant is an address, handle, or other identity seen in source data.
A durable person is a profile the user chooses to maintain. Identity bindings
connect them; matching display names alone do not merge people. Profile facts
retain evidence and resolution history. User pins and explicit merge or split
actions have their own contracts. See [people and profiles](../usage/people.md).

Identity review decisions bind to the inspected evidence and endpoint snapshot.
Changed evidence or a candidate collapse requires a new review. Optional manual
identity scoring creates suggestions and journals proposals; it does not
accept them. The daemon checks local blockers before sending eligible pairs
to the fixed provider and checks consent at each provider attempt. Consent
changes wait for requests already admitted by that daemon. Provider I/O holds
no archive writer gate or database write transaction; local mutations retain
the daemon's normal coordination. See the
[review and scoring contract](../api-server.md#identity-match-review-and-scoring).

### Each external operation has its own scope

Provider sync, identity discovery, CardDAV publication, remote image downloads,
remote deletion, and optional model processing can contact services. Keyword
search and ordinary archive reads operate on stored data. Profile inference,
external enrichment, document extraction, and embedding configuration have
distinct consent and scope rules; see [configuration](../configuration.md).

### Upstream deletion and local removal are separate

Staging writes a reviewable manifest for one exact source. Execution requires
explicit consent from the invoking client. It records source-deletion state
while retaining archived messages and attachment content. Local commands such
as `gc` and `delete-deduped` can remove archive data and have separate
confirmation and backup rules. See [deletion](../usage/deletion.md) and
[deduplication](../usage/deduplication.md).

## Read further

- [Storage](storage.md): database tables, attachments, and rebuildable caches.
- [Search ranking](search-ranking.md): search-mode and backend contracts.
- [PostgreSQL](postgresql.md): setup and feature boundaries.
- [Backup repository format](backup-format.md): snapshot and restore contracts.
- [Development](../development.md): build, test, and contributor workflows.

This page describes implemented behavior. Historical designs and engineering
plans are kept in the repository's `docs/internal/` directory, outside public
navigation; their task lists are not a roadmap or proof of current behavior.

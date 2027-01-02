---
title: Backup Repository Format
description: How msgvault's backup command coordinates capture with the daemon and materializes restores. The on-disk repository format specification lives with the backup engine, go.kenn.io/kit.
---

The repository/pack format specification — layout, object encodings, versioning, page maps, and the manifest schema — is implemented by [`go.kenn.io/kit`](https://go.kenn.io/kit)'s `backup` and `pack` packages, which msgvault uses as a library. The full specification lives with the engine: see `backup/FORMAT.md` in that module.

msgvault's own schema queries, layout names (`msgvault.db`, the `attachments/` content directory), excluded paths, and manifest stats live in `internal/backupapp`, which implements the engine's `backup.App` interface. The manifest's `msgvault_version` key and `stats` payload are msgvault-defined; their wire encoding is frozen at format v1, so existing repositories stay readable across this change.

This page covers what's specific to msgvault's use of the engine: how `backup create` coordinates with a running msgvault daemon, and what a restore materializes.

## Freeze Protocol

To capture a transactionally consistent database image while the daemon is running:

1. The backup subprocess calls the daemon's same-host-only (loopback, or the daemon's own bind address), authenticated `POST /api/v1/backup/freeze/begin`, which acquires the daemon's serial operation gate (pausing conflicting maintenance work). Analytics cache builds, identity cache refreshes, and HTTP API reads run outside that gate and can hold SQLite read marks that keep the checkpoint below busy. Begin therefore cancels running cache and identity refreshes, holds new ones until the freeze ends, and takes the analytics builder lock (`<analytics dir>.builder.lock`) to confirm no builder in another msgvault process is still reading. It then freezes new API reads at the gate (holding them until the freeze ends, or returning `503 operation_in_progress` if the freeze outlives the gate wait), lets in-flight API reads finish for a five-second grace window before canceling any remaining ones, and cancels detached stats or virtual-account snapshot refreshes. If any daemon reader still does not stop within 30 seconds, Begin releases every gate and fails with `503 backup_readers_busy`, naming the blocking work or request path and its age. Interrupted cache and identity refreshes run again once the freeze ends. Begin then returns a token. A five-minute watchdog on the daemon auto-releases the gate if the backup dies. This allows the engine's checkpoint retry waits, which can total about 260 seconds when an unmanaged reader holds a snapshot.
2. The subprocess opens its own SQLite connection, runs `PRAGMA wal_checkpoint(TRUNCATE)` (with bounded retries) until the WAL is empty, then pins a read transaction — from this point the main database file bytes cannot change under it.
3. It immediately calls `freeze/end` with the token. The gate is released and normal daemon writes resume; the pinned transaction alone keeps the file image stable for the page scan. Database geometry, statistics, and attachment locators are all read inside the pinned transaction.

The freeze window covers checkpointing and pinning the read transaction, not
the full backup. It can take minutes when a reader the daemon does not manage, such as a
separate `msgvault` command or a `sqlite3` shell, delays the checkpoint. If the watchdog expires, the backup fails; it
never continues with an expired token. A crashed backup can hold conflicting
daemon writes for up to five minutes before the watchdog releases the gate.
`backup create` refuses to run unfrozen against a live daemon: if the daemon's
runtime record cannot be resolved, the backup fails rather than risking a torn
read.

## Restore

`backup restore` materializes one snapshot into a target directory as a usable archive home: the database written run-by-run at `page × page_size` from the materialized page map, a complete attachment store, and captured extras at their recorded relative paths and file modes (tree entry paths are re-validated as local and traversal-free before writing). It refuses a non-empty target without `--overwrite` and refuses the live archive home of a running daemon outright.

The attachment store is representation-neutral. By default, msgvault asks the
engine to import compatible repository packs using the target packstore's
configured limits. The importer validates pack structure, cross-checks the
repository index against the immutable footer, and bounded-reads and SHA-256
verifies every snapshot-selected entry. Compatible selected entries gain
authority through the staged database's pack catalog; entries over the target
blob limit and entries from a well-formed but incompatible pack are
materialized through the ordinary loose path. Unselected entries copied as
part of an immutable pack never gain read authority. Corruption is a hard
restore error, not a reason to fall back.

Publication ordering keeps the visible archive safe: loose fallback bytes and
verified pack files are durable before one transaction replaces the staged
database's pack records and selected mappings. That transaction runs after
database page materialization and before the manifest-statistics comparison
and optional `PRAGMA integrity_check`. The database is published only after
the final catalog passes those enabled checks. A crash can leave an unauthorized pack
file, but cannot publish a mapping to an absent pack; retries remain
idempotent whether normal maintenance later adopts, removes, or retains the
orphan.

Restore is self-verifying, in layers. During materialization every blob read re-derives its SHA-256 identity (the pack reader's normal contract) and every database page is additionally checked against the snapshot's page-hash map before it is written — so a page-map bug cannot silently place correct bytes at the wrong offset. After materialization the restored database reproduces the manifest's recorded stats through exactly the queries capture ran inside the freeze window. Passing `--integrity-check` additionally requires the staged database to pass SQLite's full `PRAGMA integrity_check`; msgvault omits that scan by default because it can dominate restore time for large databases without replacing the always-on cryptographic checks. The end-to-end test further proves the restored file is byte-identical to the live database as it existed at capture time, including for parent snapshots restored from an incremental chain. All files, and the directory entries naming them, are fsynced before restore reports success. Pack reads are grouped by pack with a `--jobs` worker bound (1 = strictly serial for spinning-disk repositories); serial and parallel restores produce byte-identical content. Restoring an old backup onto a newer msgvault goes through normal schema migration at first open, the same path as any upgrade.

`--loose-attachments` leaves the optional importer disabled and clears restored
pack metadata after publication, preserving the downgrade/recovery path. A
fresh target is then fully loose. An overwritten target can retain old,
uncataloged pack files that normal maintenance may rediscover.
`unpack-attachments` processes cataloged packs only, so a fresh restore target
is the only path that currently guarantees a fully loose physical layout.
Conversely, ordinary overwrite replaces packed authority with the snapshot's
membership; maintenance may reclaim old packs whose content belonged only to
the newer target.

## Limitations

- The daemon operation gate is held only through the freeze protocol (checkpoint plus read-transaction pin), not through attachment capture. A gated operation that deletes attachment files (such as `remove-account`) while a backup is still capturing can therefore delete a file the frozen database still references; the backup then fails loudly with a read or hash error and can be retried after the deletion completes. This is a deliberate trade: holding the gate — and with it every daemon write — for the full capture window would be far more disruptive than a rare retryable backup failure. A snapshot that completed is unaffected: it captured every file it references.
- Repository encryption and retention (`forget`/`prune`) are not yet implemented; see the engine's `backup/FORMAT.md` roadmap for the settled design.

# Agent guide

Instructions for all coding agents in this repository. Read [CONSTITUTION.md](CONSTITUTION.md) first; `CLAUDE.md` imports this file, so keep shared project guidance here. Rely on linters and hooks (`prek`, `make lint-ci`, `make docs-check`) for mechanical checks, and read the owning guide before editing a specialized subsystem.

## What msgvault Is & How It Fits Together

msgvault is a local-first, open-source archive for long-lived personal communications and relationships — email, chat, meetings, calendars, contacts, and local exports — kept on the user's own hardware. It exists so users own their history independently of upstream providers, search and analyze messages and files locally, connect scattered addresses and handles into durable people profiles, and stage upstream deletions without losing local archives.

Three architectural boundaries guide most engineering decisions here:

- **One daemon owns archive access (`cmd/msgvault`, `internal/api`, `internal/scheduler`)**: The daemon manages database lifecycle, serializes mutations, schedules sync/maintenance jobs, and serves the embedded Svelte Web UI (`web/`) and versioned HTTP API (`/api/v1/`). The CLI (`cmd/msgvault/cmd`), Bubble Tea TUI (`internal/tui`), MCP server (`internal/mcp`), and remote clients (`pkg/client`) talk through that daemon rather than racing on direct DB connections; only offline migration/recovery commands and embedded `pkg/archive` readers open storage directly.
- **Authoritative storage vs. rebuildable indexes (`internal/store`, `internal/attachmentstore`, `internal/query`, `internal/vector`)**: SQLite (default) or opt-in PostgreSQL plus a SHA-256 content-addressed attachment store (loose files and sealed packs) are the system of record. DuckDB/Parquet analytics caches, FTS5 full-text indexes, and optional vector indexes are derived and rebuildable, so cache failures never erase archived messages. Keeping large message bodies out of metadata scans keeps large archives fast and recoverable.
- **Observed evidence vs. curated people & external calls (`internal/importer`, `internal/identityindex`, `internal/personfacts`, `internal/activity`, `internal/carddav`)**: Syncs and imports preserve raw payloads and observed participants. Durable people profiles live in a separate curation layer linked by explicit identity bindings — matching display names never auto-merge people. Keyword search and analytics stay local, while sync, optional model/enrichment processing, and remote deletion each enforce explicit consent and scope boundaries.

## Where to Read Next

| When touching... | Read first |
| --- | --- |
| Architecture, daemon ownership, data flow, storage (`message_bodies`, Parquet, packs), PostgreSQL scope | [Architecture](docs/architecture/overview.md), [Storage](docs/architecture/storage.md), [PostgreSQL](docs/architecture/postgresql.md) |
| Build prerequisites, test scheduling, PostgreSQL/no-CGO tests, rapid property tests, `synctest` timing, benchmarks, CI & merge queue | [Development](docs/development.md) |
| Archive & HTTP API schema versions, `/api/v1/` authorization, cron schedule grammar, SQL & code conventions | [Archive schema](docs/development.md#archive-schema-version-maintenance), [API schema](docs/development.md#api-schema-version-maintenance), [Code conventions](docs/development.md#code-conventions), [SQL guidelines](docs/development.md#sql-guidelines) |
| CLI commands, flags, defaults, runtime paths, HTTP API | [CLI reference](docs/cli-reference.md), [Configuration](docs/configuration.md), [API server](docs/api-server.md) |
| Public/internal docs, writing style, changelog fragments (`docs/changelog.d/`), media/screenshots, Vercel deploy | [Docs contributor guide](docs/README.md), [Engineering records](docs/internal/README.md) |

## Build and Test

- **Worktree binary**: Use `make build` for a local binary; `make install` overwrites the user's installed binary and requires intentional authorization.
- **Go tests and tags**: Every `go test` needs `-tags "fts5 sqlite_vec"` because SQLite FTS5 and vector extensions are tag-gated. Run the packages you changed (`make test` runs the full SQLite suite). PostgreSQL uses `MSGVAULT_TEST_DB` targets in [Development](docs/development.md#postgresql-tests) (`make test-pg-both`; `make test-pg-nocgo` covers the CGO-disabled, tag-free library profile).
- **Checks and hooks**: Run `prek run` (`make fmt`) before committing, `prek run --stage pre-push` (`make lint-ci`, `make huma-check`) before pushing, `go vet ./...` after Go changes, `make api-check` / `make web-check` / `make web-test` for API/Web UI changes, and `make docs-check` after docs changes.
- **Tool lookup**: Run checks and retries with the inherited `PATH`. If a tool is missing, tell the user which command needs it. Do not locate another executable or change `PATH` to run the check.
- **Trimmed builds and time zones**: Builds pass `-trimpath` so worktrees share one Go build cache, making `runtime.Caller` and stack paths module-relative; use package-relative paths instead. Any test package loading a named time zone must import `time/tzdata` in a `_test.go` file (trimmed builds cannot fall back to `GOROOT` and Windows lacks a system tzdb).
- **Test data isolation**: `config.NewDefaultConfig()` sets both `HomeDir` and `Data.DataDir` to `~/.msgvault`, and changing `HomeDir` later leaves `Data.DataDir` unchanged. Tests constructing config directly must point `Data.DataDir` to a temp dir before writing or purging attachments.
- **Test cleanup order**: Stop a worker, watcher, or server and wait for it to exit in a `t.Cleanup` registered after the cleanups that remove its temp directory and close its database, so it runs before them. Remove that directory and close that database in a `t.Cleanup` too, since a `defer` runs before every cleanup.
- **Assertions and real behavior**: Use testify directly (`require.X` for fatal preconditions, `assert.X` for checks, `(want, got)` order — never `t.Error*`/`t.Fatal*`) and keep `internal/testutil` for non-assertion helpers. Exercise real code, parsers, or built artifacts instead of stubbing scripts in synthetic trees or grepping files for implementation text ([Build tags and assertions](docs/development.md#build-tags-and-assertions)).

## Code, SQL, and Schema Boundaries

- **Contexts**: Functions doing DB, HTTP, or subprocess work take `ctx context.Context` first and forward it; call `context.Background()` only at a process root. Use `context.WithoutCancel(ctx)` only for post-cancel work (failed sync run, resume checkpoint, cleanup) with a brief comment explaining why. Tests use `t.Context()`, while `t.Cleanup` runs after `t.Context()` is canceled and must use `context.WithoutCancel(t.Context())`.
- **Store and SQL**: Route DB access through `Store`. Never use `SELECT DISTINCT` with JOINs — use `EXISTS` subqueries to eliminate duplicates at the source ([SQL guidelines](docs/development.md#sql-guidelines)). Never JOIN or scan `message_bodies` in list, aggregate, or search queries: fetch bodies by primary key (`WHERE message_id = ?`) for single-message details, and use FTS5 (`messages_fts`) for text search (falling back to `subject` and `snippet` only).
- **Cron schedules**: Parse schedules with `cronexpr.Parser` and `ValidateCronExpr` using `go-cron`'s grammar as-is; keep `web/src/lib/settings/cron.ts` and `cron-corpus.json` in sync ([Cron schedule parsing](docs/development.md#cron-schedule-parsing)).
- **Schema and API contracts**: Embedded `pkg/archive` readers open without DDL and require an exact `store.SchemaVersion`, so increment it for any main archive schema/index change or required migration ([Archive schema](docs/development.md#archive-schema-version-maintenance)). An additive HTTP API change needs no version bump. Bump `api.APISchemaVersion`, with a contract marker, only for a change that breaks existing clients (next major) or when a client must require the new behavior from an older server (next minor) ([API schema](docs/development.md#api-schema-version-maintenance)). Classify every `/api/v1/` route in `internal/api/operation_policy.go` so agent grants and read-only remote clients cannot reach owner-only endpoints.

## Privacy, Documentation, and Agent Guardrails

- **Local sources**: Tests and agents must never read the real `~/Library/Messages` folder. Use synthetic fixtures in a temporary home. Never put raw local output in a PR, issue, document, or fixture.
- **Privacy and test data**: msgvault is a public repository for personal archives — never name private downstream projects in public artifacts, describe reusable requirements generically, and run the private-data scrub before publishing. Use synthetic names and reserved example addresses in ordinary fixtures; the provenance-documented Enron fixture on the `docs-fixtures` orphan branch and its docs screenshots are the sole exception ([Media](docs/README.md#media)) and must not be reused in ordinary tests. For archives/importers, inspect schemas and aggregate metadata before recommending external services, and do not display personal content or identifiers unless needed and authorized.
- **Documentation and release notes**: Add unreleased notes as fragments in `docs/changelog.d/<topic>.md` rather than editing `## Unreleased` in `docs/changelog.md` ([Add a release note](docs/README.md#add-a-release-note)) to avoid conflicts. Keep website, Markdown companions, `README.md`, and docs aligned, distinguishing the latest release from `main` ([docs/README.md](docs/README.md)).
- **Roborev**: Never run `roborev review` in any form, or invoke a roborev skill, unless the user explicitly asks (other roborev CLI commands may be used when appropriate).

## Git and Pull Request Rules

1. Complete all requested steps. If you changed files, inspect `git diff` and `git status`, include formatting and generated output, and commit before ending the turn without asking permission; preserve unrelated work.
2. Run `prek run` before committing and `prek run --stage pre-push` before pushing.
3. Use Conventional Commits (`type(scope): summary`) for commits and PR titles (PRs squash-merge and drive releases/notes): `feat`, `fix`, `perf`, or non-behavior `refactor`, `test`, `docs`, `build`, `ci`, `chore`; mark breaking changes with `!` before `:` and a `BREAKING CHANGE:` footer.
4. End every commit with `Co-authored-by:` naming the agent; end every PR description with `Model used: <model>` (e.g., `Model used: Opus 5.5`) and `Co-authored-by:` (squash-merge keeps only the PR body).
5. Write issues and PRs in English. State whether the PR delivers a user-facing or developer-experience benefit; focus descriptions on problem, resulting behavior, and review boundaries, omitting routine `Validation`/`Test plan` command-run sections.
6. **Before opening a PR**: build for a real use and run on real data where applicable (note what it did); make the PR useful on its own (no dependency on unmerged follow-ups or guards for unshipped `main` behavior); extend the closest existing command, importer, query, or library and name it (or explain why not); omit unused options, states, paging, flags, or API surface; review your diff like a maintainer (cut duplicates of `main` and uncalled code, rethink designs when findings cluster); check schema, API, and protocol versions against `main` before pushing. For uncertain upstream work, prefer a focused draft PR linked to the motivating issue.
7. **Fork PRs only**: keep at most one unreviewed PR per stack and 10 open PRs total; at 10, hold the next PR and tell the user.

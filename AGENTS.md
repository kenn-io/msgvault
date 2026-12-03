# Agent guide

Instructions for all coding agents in this repository. Read [CONSTITUTION.md](CONSTITUTION.md) first; `CLAUDE.md` imports this file, so keep shared project guidance here. Rely on linters and hooks (`prek`, `make lint-ci`, `make docs-check`) for mechanical enforcement, and read the owning guide before editing a specialized area.

msgvault archives communications and relationships on the user's own hardware. The daemon owns archive access; the CLI, Web UI, TUI, HTTP API, and MCP server share it.

## Where to Read Next

| When touching... | Read first |
| --- | --- |
| Architecture, daemon ownership, data flow, storage (`message_bodies`, Parquet, packs), PostgreSQL scope | [Architecture](docs/architecture/overview.md), [Storage](docs/architecture/storage.md), [PostgreSQL](docs/architecture/postgresql.md) |
| Build prerequisites, test scheduling, PostgreSQL/no-CGO tests, rapid property tests, `synctest` timing, benchmarks, CI & merge queue | [Development](docs/development.md) |
| Archive & HTTP API schema versions, `/api/v1/` authorization, cron schedule grammar, SQL & code conventions | [Archive schema](docs/development.md#archive-schema-version-maintenance), [API schema](docs/development.md#api-schema-version-maintenance), [Code conventions](docs/development.md#code-conventions), [SQL guidelines](docs/development.md#sql-guidelines) |
| CLI commands, flags, defaults, runtime paths, HTTP API | [CLI reference](docs/cli-reference.md), [Configuration](docs/configuration.md), [API server](docs/api-server.md) |
| Public/internal docs, writing style, changelog fragments (`docs/changelog.d/`), media/screenshots, Vercel deploy | [Docs contributor guide](docs/README.md), [Engineering records](docs/internal/README.md) |

## Build and Test

- **Worktree binary**: Use `make build` for a local binary. `make install` modifies the user's installed binary and requires intentional authorization.
- **Go tests**: Every `go test` invocation needs `-tags "fts5 sqlite_vec"`. Run the packages you changed; `make test` runs the full SQLite suite. For PostgreSQL, use the `MSGVAULT_TEST_DB` targets in [Development](docs/development.md#postgresql-tests) (`make test-pg-both`; `make test-pg-nocgo` is the CGO-disabled, tag-free PostgreSQL library profile).
- **Formatting, lint, and checks**: Run `prek run` (`make fmt`) before committing, `prek run --stage pre-push` (`make lint-ci`, `make huma-check`) before pushing, `go vet ./...` after Go changes, `make api-check` / `make web-check` / `make web-test` when touching the API or Web UI, and `make docs-check` after docs changes.
- **Trimmed builds and time zones**: Builds use `-trimpath`, so never locate files via `runtime.Caller` or stack traces (use package-relative paths). Any test package loading a named time zone must import `time/tzdata` in a `_test.go` file.
- **Test data isolation**: Tests that construct configuration directly must set `Data.DataDir` to a temporary directory before writing or purging attachments; changing `HomeDir` after `config.NewDefaultConfig()` does not change `Data.DataDir`.
- **Assertions and real behavior**: Use testify directly (`require.X` for setup/fatal preconditions, `assert.X` for checks, `(want, got)` order — never `t.Error*`/`t.Fatal*`); keep `internal/testutil` for non-assertion helpers. Exercise production behavior, real parsers/validators, or built artifacts — do not copy scripts into synthetic trees to stub their primary commands, and do not write shell tests that grep scripts, workflows, config, or docs for implementation text. See [Build tags and assertions](docs/development.md#build-tags-and-assertions).

## Code and SQL Conventions

- **Contexts**: A function doing database, HTTP, or subprocess work takes `ctx context.Context` first and forwards it; call `context.Background()` only at a process root. Use `context.WithoutCancel(ctx)` only for work that must finish after cancellation (failed sync run, resume checkpoint, cleanup) with a short comment explaining why. Tests use `t.Context()`, and `t.Cleanup` callbacks use `context.WithoutCancel(t.Context())` because `t.Context()` is already canceled there.
- **Store and SQL**: Route database operations through `Store`. Never use `SELECT DISTINCT` with JOINs — use `EXISTS` subqueries ([SQL guidelines](docs/development.md#sql-guidelines)). Never JOIN or scan `message_bodies` in list, aggregate, or search queries: fetch bodies by primary key (`WHERE message_id = ?`) for single-message details, and use FTS5 (`messages_fts`) for text search (falling back to `subject` and `snippet` only).
- **Cron schedules**: Use `cronexpr.Parser` and `ValidateCronExpr` without adding custom grammar rules; keep `web/src/lib/settings/cron.ts` and `cron-corpus.json` in sync per [Cron schedule parsing](docs/development.md#cron-schedule-parsing).

## Core Invariants

- **Archive and API schema versions**: Increment `store.SchemaVersion` for any main archive schema change (including indexes) or required data migration; embedded readers open without DDL and require an exact version match ([Archive schema](docs/development.md#archive-schema-version-maintenance)). Bump `api.APISchemaVersion` and add a contract marker for any HTTP API contract change ([API schema](docs/development.md#api-schema-version-maintenance)), and classify every `/api/v1/` operation in `internal/api/operation_policy.go`.
- **Privacy and test data boundary**: Never name private downstream projects or codebases in public artifacts; describe reusable requirements generically and run the private-data scrub before publishing. Use synthetic names and reserved example addresses in ordinary fixtures — never real people's names, email addresses, or identifiers. The provenance-documented Enron Web UI fixture on the `docs-fixtures` orphan branch and its derived docs screenshots are the sole exception ([Media](docs/README.md#media)) and must not be reused in ordinary tests. For archives and importers, inspect schemas and aggregate metadata before recommending external services, and do not display personal content or identifiers unless needed and authorized.
- **Roborev**: Never run `roborev review` in any form, or invoke a roborev skill, unless the user explicitly asks for it. Other roborev CLI commands may be used when appropriate.

## Documentation

- Add unreleased changelog entries as individual fragments in `docs/changelog.d/<topic>.md` rather than editing `## Unreleased` in `docs/changelog.md` ([Add a release note](docs/README.md#add-a-release-note)).
- Keep the website, Markdown companions, `README.md`, and docs aligned, distinguishing the latest release from newer `main` functionality. Follow [docs/README.md](docs/README.md) for writing style, page ownership, media, and checks.

## Git and Pull Request Rules

1. Complete all requested steps. If you changed files, inspect `git diff` and `git status`, include formatting and generated output, and commit before ending the turn without asking permission. Preserve unrelated work.
2. Run `prek run` before committing and `prek run --stage pre-push` before pushing.
3. Use Conventional Commits (`type(scope): summary`) for commit subjects and PR titles (PRs squash-merge and drive releases/notes): `feat`, `fix`, `perf`, or non-behavior `refactor`, `test`, `docs`, `build`, `ci`, `chore`. Mark breaking changes with `!` before `:` and a `BREAKING CHANGE:` footer.
4. End every commit message with a `Co-authored-by:` trailer naming the agent. End every PR description with `Model used: <model>` (e.g., `Model used: Opus 5.5`) and the `Co-authored-by:` trailer (since squash-merge keeps only the PR body).
5. Write issues and PRs in English. PRs must deliver a user-facing or developer-experience benefit and state which one. Focus PR descriptions on the problem, resulting behavior, and review boundaries; do not add routine `Validation`, `Test plan`, or command-run sections (CI carries routine checks).
6. **Before opening a PR**: build for a real use and run the change on real data where applicable (and note what it did); make the PR useful if nothing after it merges (no code depending on unmerged follow-ups or guards for things `main` cannot do yet); extend the closest existing command, importer, query, or library and name it in the body (or explain why not); add only what the change uses now (omit unused options, states, paging, flags, and API surface); review your diff like a maintainer (cut what `main` already does and anything without a caller, and rethink designs when review findings cluster in one area); check that schema, API, and protocol version numbers are still the next ones free on `main` before each push. For uncertain upstream contributions, prefer a focused draft PR linked to the motivating issue.
7. **Fork PRs only**: keep at most one unreviewed PR per stack (wait for maintainer review before opening the next) and at most 10 open PRs total; at 10, hold the next PR and tell the user.

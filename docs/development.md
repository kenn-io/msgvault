---
title: Development
description: Build, test, lint, and code conventions.
---

## Conversation policy runtime

Daemon initialization runs schema recovery, whole-archive policy configuration,
expiry and a cleanup attempt before consumers start. Keep the cancellation root
for the daemon lifetime; each worker pass captures its own publication authority.
Periodic refresh uses current sanitized settings. On reload failure, expiry uses
persisted validated settings and cleanup continues without replacing them.

Authorized ingest and worker commands use the policy writer initializer.
Read-only commands and previews use `openInitializedStoreForInvocation`: it
validates the existing schema without DDL, policy configuration, expiry, dirty-hint
draining, cleanup or attachment packing. A preview must not acquire mutation
behavior merely because its command also offers an apply mode. Child commands
own confirmation flags; parent routing selects subcommands only.

Runtime regressions use synthetic SQLite archives and isolated PostgreSQL test
databases. Native cleanup tests require the matching `sqlite_vec` or `pgvector`
profile.

## Build

The macOS and Linux builds require Go 1.27.5+, Bun 1.4.4+, Node.js (22.23.4+ on
22.x, 24.22.1+ on 24.x, or 26.12.1+), and a C/C++ compiler. The Make targets install
the pinned browser dependencies when `web/package.json` or `web/bun.lock`
changes, then embed the production UI in the Go binary; Node runs the embed
validator in that path. On Debian/Ubuntu also install `libsqlite3-dev`, which
provides the `sqlite3.h` header needed to compile the default `sqlite_vec`
extension.

### macOS and Linux

```bash
# Debug build
make build

# Release build (optimized, stripped)
make build-release

# Install to ~/.local/bin or GOPATH
make install

# Homebrew formula build into $BINDIR (default bin/)
make homebrew VERSION=1.2.3
```

`make homebrew` is the normal build with `DISTRIBUTION=homebrew`, so the binary
refuses `msgvault update` and points at `brew upgrade msgvault`. It adds the
`duckdb_use_lib` tag, which links a system `libduckdb`; set `CGO_LDFLAGS` (and
`CGO_CFLAGS` for headers) when that library is outside the default search path.

### Share the Go build cache across worktrees

Make targets compile Go with `-trimpath`, so binaries record module-relative
source paths instead of absolute ones. Without it, Go caches every package
separately for each checkout directory, and each git worktree grows the build
cache by another full copy. With it, identical source in any checkout reuses
the same cache entries.

- Run `make <target> GOFLAGS=-trimpath=false` to opt out for one command.
- Plain `go` commands outside Make do not add the flag. Run
  `go env -w GOFLAGS=-trimpath` to make it your default; Make keeps any value
  saved that way.

Debuggers need a source mapping for trimmed binaries:

- `dlv debug` and `dlv test` inherit `GOFLAGS` and cannot find source files.
  Pass `--build-flags=-trimpath=false`. Debug builds disable optimizations, so
  they never shared cache entries anyway.
- For `dlv exec` or `dlv attach` on a trimmed binary, start Delve from the
  repository root and run `config substitute-path -guess` (Delve 1.24 or
  later). It maps the module path to your checkout, the standard library to
  `GOROOT`, and dependencies to the module cache.

### Windows

Use the PowerShell helper from the repository root to compile the Go binary.
It selects the host architecture automatically and embeds assets already in
`internal/web/dist`; it does not build the browser application.

For a binary with the Web UI, first run `make web-embed` in an MSYS2 shell
with GNU Make, Bun, and Node.js available. This builds and validates the browser
assets. Then run the PowerShell helper:

```powershell
# Debug Go build
.\scripts\build.ps1

# Optimized, stripped Go build
.\scripts\build.ps1 -Release
```

Go and [MSYS2](https://www.msys2.org/) are required because msgvault uses CGO.
Install the compiler for your Windows architecture:

```powershell
# Windows AMD64 (run from PowerShell)
C:\msys64\usr\bin\pacman.exe -S --needed mingw-w64-x86_64-toolchain
```

For Windows ARM64, install CMake and Ninja from an MSYS2 CLANGARM64 shell:

```bash
pacman -S --needed mingw-w64-clang-aarch64-cmake \
  mingw-w64-clang-aarch64-ninja
```

The first ARM64 build downloads a checksum-verified LLVM-MinGW toolchain,
compiles the pinned DuckDB native library, and caches both under
`%LOCALAPPDATA%\msgvault\build-cache`; subsequent builds reuse them. Set
`MSGVAULT_BUILD_CACHE` to use another cache location, or pass `-RebuildDuckDB`
to rebuild the cached library.

### Container builds

The repository's `Dockerfile` builds the embedded Web UI and the msgvault
binary. To build a local image and run its runtime checks:

```bash
docker buildx build --load --tag msgvault:dev .
scripts/smoke-container.sh msgvault:dev
```

On Linux AMD64 the default image uses DuckDB optimized for x86-64-v3.
If your NAS or server lacks AVX2 or another
[required CPU feature](setup.md#runtime-requirements), run these commands
from the repository root to build and test a portable image.

```bash
docker buildx bake --load portable
scripts/smoke-container.sh msgvault:dev-portable
```

You can also select the portable build with a Dockerfile argument.

```bash
docker buildx build --platform linux/amd64 --build-arg DUCKDB=portable \
  --load --tag msgvault:dev-portable .
```

The portable build compiles DuckDB for baseline x86-64 and links it with
`duckdb_use_static_lib`. It uses the same DuckDB revision and extensions as
the default image. The first build takes longer and uses two compiler jobs
by default. Add `--build-arg DUCKDB_BUILD_JOBS=1` to `docker buildx build`
to reduce peak memory. You can also build on a faster AMD64 machine and
transfer the image with `docker save` and `docker load`.

To build both AMD64 images together, run `docker buildx bake --load amd64`.
The local tags are `msgvault:dev` and `msgvault:dev-portable`.
Set `OCI_VERSION` to replace `dev` in both tags.

Use the `oci` target to export archives of the default images.

```bash
docker buildx bake oci
```

It exports `dist/amd64.oci.tar` and `dist/arm64.oci.tar` for Linux AMD64 and
ARM64. The builder needs support for both target architectures, either through
native workers or emulation. Override `OCI_OUTPUT_DIR` to change the output
directory. `VERSION`, `COMMIT`, and `BUILD_DATE` set the binary metadata;
`OCI_VERSION` and `REVISION` set the image's version and source-revision labels.
Defaults identify a development build.

Image builds run checks against a temporary empty archive: database
initialization, a DuckDB query, and the embedded Web UI and its JavaScript
asset. The runtime smoke also starts from environment variables without a
config file and verifies that its minted daemon key survives a restart.
`scripts/smoke-container.sh` repeats these checks in the loaded image
with networking disabled, and waits for the image's health check to pass. The
runtime image is distroless, so both mount Busybox for the shell and tools that
`scripts/smoke-image.sh` needs. These commands build and check local artifacts;
they do not publish them.

Repository-owned release-publishing workflows and the old release/tagging
scripts have been removed. Pushing a tag no longer invokes those publishers. The
Docker inputs, local build commands, installers, and ordinary CI remain
available.

### Check a standalone executable

Run the standalone contract against an already built or extracted executable
on macOS or Linux:

```bash
make smoke-standalone BINARY=/absolute/path/to/msgvault
```

The check copies only the executable to a temporary directory with spaces,
clears its environment, and uses a new temporary home. It imports one
synthetic email into SQLite, builds the Parquet cache, and requires the exact
result of a DuckDB-specific query. It stops its daemon and removes the home
on exit. It never reads a personal archive or rebuilds/installs the binary.

A developer host can still supply shared libraries even with a cleared
environment. For a clean Linux check, run the same script in a stock runtime
with networking disabled; use an executable built for the container's native
architecture:

```bash
docker run --rm --network none --read-only --tmpfs /tmp:rw,exec \
  --mount type=bind,src=/absolute/path/to/msgvault,dst=/artifact/msgvault,readonly \
  --mount type=bind,src="$PWD/scripts/smoke-standalone.sh",dst=/smoke.sh,readonly \
  debian:bookworm-slim sh /smoke.sh /artifact/msgvault
```

The Linux CI build uses Debian bookworm as its compiler baseline and transfers
its AMD64 and ARM64 executables to separate stock bookworm runtime jobs. Those
jobs install no build tools or DuckDB. They complement the Docker-image smoke
above, which checks a different build and its packaged runtime. They do not
publish release assets.

See [runtime requirements](setup.md#runtime-requirements) for the inspected
v0.23.0 requirements; a passing check on one host does not certify other OS
versions or architectures.

The default builds link prebuilt go.duckdb.org DuckDB libraries, which need
x86-64-v3 instructions (AVX2, FMA, BMI1, BMI2, LZCNT, MOVBE) on Windows and
Linux AMD64. `internal/cpucheck` stops msgvault with a message on CPUs without
them. Two CI jobs check this under emulation:

- The `build-windows` job runs the built `msgvault.exe` under Intel SDE as a Core 2
  and as a Sandy Bridge CPU, and checks the message and exit code.
- A Linux job runs the AMD64 executable under QEMU as a Core 2 (Penryn) and
  as a Sandy Bridge, and checks the same. It then runs the standalone check
  above on an emulated Haswell, so a dependency that needs more than
  x86-64-v3 fails CI. The daemon and its import and cache workers
  re-execute msgvault, so the job uses binfmt_misc to start every copy of
  that binary under QEMU, not only the CLI.

## Test

```bash
# Run all tests
make test

# Verbose output
make test-v

# Build the CLI and exercise search and thread reading on a synthetic archive
make test-cli-e2e
```

`test-cli-e2e` uses an isolated archive and a fixed synthetic embedding provider.
Linux CI runs it against the built release binary. To reuse a binary locally,
set `MSGVAULT_E2E_BINARY` to its absolute path.

### Build tags and assertions

All `go test` invocations need `-tags "fts5 sqlite_vec"`; the Make targets
supply these automatically (`make test-pg-nocgo` is the PostgreSQL-only
exception without CGO or native-driver tags).

- **Assertions**: All new or modified Go assertions must use testify directly:
  `require.X` for setup or fatal preconditions, `assert.X` for independent
  checks, with `(want, got)` argument order. Never add `t.Errorf`, `t.Fatalf`,
  `t.Fatal`, or `t.Error`. Keep `internal/testutil` for non-assertion helpers
  such as `MakeSet`, `NewTestStore`, and fixture builders.
- **Test data isolation**: Tests that construct configuration directly must set
  `Data.DataDir` to a temporary directory before writing or purging attachments.
  Changing `HomeDir` after `config.NewDefaultConfig()` does not change
  `Data.DataDir`.
- **Real behavior over stubs**: Exercise production behavior, a real
  parser/validator, or a built artifact. Do not copy scripts into synthetic
  trees, stub their primary commands, and assert the stub arguments. A fake
  command is justified only to prove a stable external contract or regression
  the real path cannot cover; explain why in the commit message. Do not write
  shell tests that grep scripts, workflows, config, or docs for expected
  implementation text; use real execution or tool-native validation.
- **Trimmed builds and time zones**: Never locate files from a path returned by
  `runtime.Caller` or a stack trace; builds use `-trimpath`, so those paths are
  module-relative (use package-relative paths instead). A test package that
  loads a named time zone must import `time/tzdata` in a `_test.go` file
  because trimmed builds cannot fall back to `GOROOT`'s zone database and
  Windows has no system database.

### Property tests (Hegel)

Use properties for contracts over synthetic inputs, such as parsers and rollups.
Write them with [Hegel](https://pkg.go.dev/hegel.dev/go/hegel), the only
property library in the repository: exercise production entry points and use
testify directly with `*hegel.T`.

Hegel ships engines for Linux and Windows on amd64 and arm64, and for macOS on
arm64. It has none for macOS on amd64. Put properties in a `*_property_test.go`
file that starts with the build constraint the existing ones use, and keep
deterministic tests and shared helpers in files without it.

`*hegel.T` implements `testing.TB`, so shared helpers can take that interface.
Its `TempDir`, `Cleanup`, and `Context` belong to the enclosing test, so cleanup
runs when the whole test ends, not after each case. A failed `assert` ends the
case at once, as `require` does. `t.Run` is not supported inside a property.

Each property runs 100 cases, so keep each case cheap. Pass
`hegel.WithTestCases(n)` when one property needs a different number. Set
`HEGEL_TEST_CASES=N` for a larger budget in one run; it does not change a
property that passes `WithTestCases`. `go test -short` runs 10 cases.

Local runs use a fresh random seed. When Hegel detects CI (`CI=true`, for
example), it uses a fixed seed, so pull request checks repeat the same inputs.
`HEGEL_SEED=N` selects a seed in both.

When a property fails, Hegel shrinks the input, prints the drawn values, and
ends the report with a `hegel.WithReplay("...")` option. Add that option to the
`hegel.Test` call to run only that input, and remove it after the fix, because a
replay that no longer fails is an error. Local runs also save the failure in the
package's `.hegel/` directory (ignored by Git) and try it first next time. CI
saves nothing there. Turn useful shrunk inputs into ordinary regression cases.

A weekly or manually dispatched property-discovery workflow runs
`TestPropertyAnnualTemperatureRollups` and `TestPropertyMessageIDContract`
with 10,000 cases each and a fresh seed. When it fails, it keeps the seed,
commit, and test log, which contains the replay option, for 14 days. To repeat
the whole run, check out that commit and set the recorded `HEGEL_SEED` and
`HEGEL_TEST_CASES`.

### Lock checks (go2tla)

An ordinary test runs a few orders of overlapping callers.
[go2tla](https://github.com/kenn-io/go2tla) reads the real Go functions and
tries every order, and every result that a stub allows. Its tests are named
`TestGo2tla...`, live in `*_go2tla_test.go` beside the code, and call
`lockcheck.Prepare(t)` first.

**When to write one.** Add or extend a check when a change adds a lock, holds
one across more calls, changes who releases it, or changes the order of two
locks. A rule inside one critical section, or inside the database, needs an
ordinary test. So does code that go2tla cannot read: do not rewrite production
code to suit the tool.

Every check needs three parts:

- the rule, on the real functions
- a reach test: `ExpectViolation` on a rule that says the interesting state never
  happens
- a control: the same rule fails on a copy with its protection weakened

Write the assumptions beside the check: what each stub stands for, how many
callers run, and where a panic can start.

**Run them.**

```bash
go test -tags "fts5 sqlite_vec" -count=1 -v -run '^TestGo2tla' ./internal/cachebuild
```

The first run downloads the checker, about 2 MB, into the user cache directory.
The go2tla version in `go.mod` fixes the checker's version and checksum. Without
network the check skips and the other tests run as usual. In CI a missing checker
fails the test. The checks read source code, which is the same on every platform,
so they leave out the Windows and pgvector builds.

**Read a failure.**

| Output | Meaning |
|---|---|
| `invariant X violated`, `deadlock` | Some order of the callers breaks the rule. The last step is where it broke. Fix the code, not the rule. |
| `expected X to fail` | A control or reach test no longer fails. The check may have lost its subject. |
| `the scenario cannot be read` | The code now calls something go2tla does not know. Add the stub it names in the same change. |
| `Nothing was proven` | The search stopped early. This is not a pass. |

go2tla's own guide is in the `skills` directory of the module:
`go list -m -f '{{.Dir}}' go.kenn.io/go2tla`.

### Timing waits

Use `testing/synctest` bubbles for work owned by the test process, including
goroutines, channels, timers, tickers, and fakes. Advance virtual time with
`synctest.Sleep` and wait for durable state with `synctest.Wait`.

Keep real waits for PostgreSQL and SQLite locks, database clocks, network
requests, subprocesses, DuckDB, and operating-system events. A timeout may
bound a wait for an observable transition; do not make runner throughput a
correctness requirement (such as ten polls within one second).
Call Kit's `stacktest.Dump(t)` before failing a timeout while waiting on goroutines.

`make lint` and `make lint-ci` build a pinned golangci-lint with Kit's
`kennlint` plugin and run its `sleeptest` and `deadlinetest` checks. Outside a
`synctest.Test` bubble, `sleeptest` rejects `time.Sleep` and `deadlinetest`
rejects sub-second `context.WithTimeout`, `context.WithDeadline`, `time.After`,
`time.NewTimer`, `time.AfterFunc`, and testify `Eventually` budgets, plus zero
or negative `Never` windows. It also checks duration fields and same-module
helper parameters whose camelCase or snake_case names contain a `timeout`,
`deadline`, `budget`, or `wait` word, including plurals. Standalone
`time.Now().Add` deadlines are checked too. A kept real wait carries
`//nolint:kennlint // sleeptest: <what it waits for>` on the flagged line.
Use `deadlinetest:` for a deadline, only when its expiry is the asserted result
or a `select` shows an event does not happen.

The same plugin runs `benchtest`, which keeps performance claims out of `Test*`
functions. It rejects wall-clock duration comparisons, process-global memory
and allocation probes such as `testing.AllocsPerRun` and
`runtime.ReadMemStats`, seeding loops of 1,000 or more iterations, and
`generate_series` or `WITH RECURSIVE` generators of 1,000 or more rows. Prove
paging and caps with a small injected page, batch, or cap size; fake the clock
or use `synctest` for timing; and move timing or memory measurements to
`func Benchmark*`. Keep a large fixture only when an external engine's hard
limit (such as PostgreSQL's `tsvector` limits or DuckDB's CSV sniffer)
requires it, with `//nolint:kennlint // benchtest: <the limit>` on the loop.

### PostgreSQL tests

`MSGVAULT_TEST_DB=postgres://...` runs PostgreSQL-backed
tests. pgvector tests require a PostgreSQL instance with the `vector`
extension and the `pgvector` build tag.

`MSGVAULT_TEST_DB=postgres://... make test-pg-nocgo` checks the PostgreSQL-only
library profile. It builds the store, query engine, Slack and Discord importers,
and HTTP API with `CGO_ENABLED=0`, then tests archive writes, full-text search,
and reads against PostgreSQL. It deliberately omits the `fts5` and `sqlite_vec`
build tags. SQLite archives, local SQLite imports, and DuckDB/Parquet analytics
require the normal CGO build; this profile does not build the standalone CLI.

The PostgreSQL deadlock tests also require permission to set
`deadlock_timeout`. They defer the blocker transaction's deadlock detector
so the write under test is the deadlock victim. For a non-superuser test
role, have the database administrator run:

```sql
GRANT SET ON PARAMETER deadlock_timeout TO test_role;
```

Replace `test_role` with the role in `MSGVAULT_TEST_DB`. This parameter grant
is sufficient; the test role does not need superuser access.

There are two PostgreSQL configurations to cover: the pgvector build
(`make test-pg`) and the shipped build, which has no pgvector tag
(`make test-pg-shipped`). Run `make test-pg-both` rather than both of those —
the tag changes the test binary of only the packages that
`scripts/pg-shipped-only-packages.sh` derives, so the second full run would reprove
the first. Each test binary builds the schema once into a template — a
SQLite file copied per test, or a PostgreSQL template database cloned per
test with `CREATE DATABASE ... TEMPLATE` (`internal/testutil/sqlite_template.go`,
`internal/testutil/pg_template.go`) — instead of replaying `InitSchema()` for
every fixture. Template clones send no schema statements through a store
connection, and a background worker drops PostgreSQL clones after cleanup.
Each database is still private to its test and still produced by the same
`InitSchema()` path. A PostgreSQL template is owned through a session advisory
lock the server releases when the binary exits. After the owner exits, a later
same-scope template build attempts to reclaim what it left behind, including
clones whose drops were pending at exit, overflowed, or failed. A role without
`CREATEDB` falls back to a private schema in the configured database. Any
other template build failure, such as a server that is still starting up,
fails only the fixture that met it, and the next fixture builds the template
again.

`dbtest.NewTestDB` copies an in-memory `schema.sql` template per test with
SQLite's backup API.
Query Parquet fixtures are built once per distinct content and copied per test,
so each test can change its own directory freely.
Query tests call `t.Parallel()`; a test that replaces a package global stays
serial and explains why in a `// serial:` comment.


### Local test scheduling

`make test` automatically overlaps the CLI, cache builder, store, API, and query shards
with the remaining SQLite packages when at least 32 CPUs and 64 GiB of available
memory are detected. The planner reserves four test-process slots for the
unsharded remainder, then divides the remaining slots across the sharded
packages, up to 16 shards each. Each slot budgets two Go execution threads
(`GOMAXPROCS=2`) and a 2 GiB memory allowance. For five sharded packages, a
32-CPU budget permits two shards per package and 128 CPUs permit twelve,
provided memory also permits them. This changes scheduling, not test coverage.

The planner emits the per-process and remainder settings with its shard count,
so execution uses the same aggregate budget. Shard builds use `go -p=1`; the
remainder uses `go test -p=4`. Memory allowances guide scheduling and do not
enforce per-process limits, including native allocations.

Detection accounts for CPU affinity and `GOMAXPROCS`. On Linux it also accounts
for visible cgroup v2 ancestor CPU quotas and remaining memory under both hard
and soft limits. macOS uses available system memory. Smaller budgets, cgroup v1,
other platforms, and unreadable limits retain the standard schedule. Detection
is a snapshot, not a reservation of resources against other workloads.

Use `TEST_PROFILE=standard` to disable automatic scaling. Setting `TEST_SHARDS`
explicitly also retains sequential package jobs with the requested shard count.
The PostgreSQL targets keep their existing connection-oriented concurrency
limits; setting `MSGVAULT_TEST_DB` disables automatic scaling in `make test` too.
CI's explicit `test-unsharded` and package-shard jobs keep their existing layout.

Go tests run through [gotestsum](https://github.com/gotestyourself/gotestsum),
a tool dependency in `go.mod`. `make test`, the PostgreSQL targets, and CI's
shuffled test steps do not rerun failed tests, because a test that fails only in
some orders would pass when rerun alone. CI's other inline test steps rerun each
failed test up to twice and list rerun tests in `gotestsum/<suite>-reruns.txt`.
Every run records its `go test -json` events in `gotestsum/<suite>.json`. CI
uploads those files as `gotestsum-<suite>-attempt-<n>` artifacts when a step
fails, when gotestsum reruns a test, and on every rerun attempt of the workflow,
so a test that failed in one attempt can be matched with its result in the next.

The shard scripts do not rerun tests. They write every shard's events to
`gotestsum/<suite>.json`, where the suite defaults to the package's last path
element. Successful shards print named passing and skipped test outcomes,
including subtests, followed by the package line `go test` prints. Failed
shards print the full verbose test output, then the package's `FAIL` line.

Bash shards balance test time with recorded durations from a package's
`testdata/shard-weights-<backend>.txt`. Only PostgreSQL store has a weights
file; a missing file keeps round-robin assignment. Unlisted tests get the median
recorded duration, and removed tests are ignored. Each successful shard line
reports its summed top-level test-seconds. Refresh
`internal/store/testdata/shard-weights-postgres.txt` from a recent successful
main run's three `test-postgres-sharded (store-*)` jobs with:

```bash
for job in <job-id> <job-id> <job-id>; do gh run view -R kenn-io/msgvault --job "$job" --log; done | cut -f3- | sed 's/^[^ ]* //' | grep -E '^--- (PASS|SKIP|FAIL): [^/ ]+ \(' | sort
```

Make targets, shard scripts, and CI's whole-package test steps run Go tests in
random order (`-shuffle=on`), so Go does not cache their results. To repeat a
failing order, pass the seed from the `-test.shuffle <seed>` output to
`go test -shuffle=<seed>`. A failed shard also prints its `-test.run=<pattern>`;
replay it with
`go test -tags "fts5 sqlite_vec" -run '<pattern>' -shuffle=<seed> <package>`.

The Race detector workflow (`.github/workflows/race.yml`) runs the SQLite
suite with `-race` every night and on manual dispatch. It does not block merges.

In CI, Vitest and Playwright retry a failed test twice and write JSON reports
under `web/test-results/vitest/` and `web/test-results/playwright/`. CI uploads
each report as a `vitest-<suite>-attempt-<n>` or
`playwright-<suite>-attempt-<n>` artifact. `MSGVAULT_PLAYWRIGHT_SUITE` names a
Playwright run's report.

### CI and the merge queue

Pull requests and `main` run the full CI suite. A pull request must pass it
before it can join the merge queue. The merge queue runs a smaller suite that
looks for breakage between separately green pull requests:

- `checks`: Linux lint, API contract, generated artifact, and vulnerability checks.
- The Linux SQLite test suite: `test` and the three `test-sharded` jobs.
- `frontend`, `web-browser`, and `web-e2e`.
- `release-linux-smoke` and `standalone-linux-runtime` for amd64 only.
- `test-postgres-sharded (store-1)` to `(store-3)`, which run the PostgreSQL schema, migration,
  and upgrade tests. The SQLite suite covers the same tests on SQLite, including
  `TestSchemaVersionContract`.

Pull requests split the slowest jobs across runners with `TEST_PART=<index>/<count>`,
which `make test-unsharded`, `make test-pg-shipped-unsharded`, and
`scripts/test-package-shards.sh` read. The jobs that save the shared Go caches
run whole on `main`, because each trims its cache to the packages it built.

Windows, arm64, pgvector, and the other PostgreSQL jobs skip merge groups. The
PostgreSQL CLI and API shards, the follow-up checks for the PostgreSQL library
without CGO, and the store concurrency repetitions skip them too. The skipped
jobs still run on every push to `main`. Only `CI gate` is a required check, so
this split needs no branch protection change.

CI jobs for pull requests, pushes, schedules, and manual runs use GitHub-hosted
runners. The `CI gate`, `changes`, `affected`, and `Sibling pins on main` jobs
take seconds and always run on the Namespace profile `namespace-profile-linux-1cpu`.

In the merge queue, every job runs on Namespace, so a shortage of GitHub-hosted
runners cannot hold up a merge. Most build and test jobs use
`namespace-profile-linux-4cpu`. `checks` and `release-linux-smoke` use
`namespace-profile-linux-8cpu` because golangci-lint can exceed
8 GB of memory and the release build can run out of memory on 8 GB. Both profiles run Ubuntu 24.04,
while most of these jobs use `ubuntu-latest` on GitHub-hosted runners. If you add
a job that runs on `merge_group`, give it the same `runs-on` expression as the
others in `.github/workflows/ci.yml`. One queue job on a GitHub-hosted runner is
enough to block every merge. Forks do not have these profiles, so the
expressions select GitHub-hosted runners outside `kenn-io/msgvault`.

These profiles use Namespace's
[Restricted access level](https://namespace.so/docs/solutions/github-actions/runner-controls/access-levels),
which disables workload access to Namespace features and APIs. GitHub fork
approvals, token permissions, and secrets are separate controls.

### Affected tests

The `affected` job works out which Go packages a pull request can affect. It
only reports for now: every test still runs. The Linux and Windows SQLite test
jobs warn when a test fails that selection would have skipped, and show how much
test time selection would have saved. Each saves its comparison as an
`affected-tests-*` artifact, which `affected-tests gather` adds up.

[`.github/affected-tests.json`](https://github.com/kenn-io/msgvault/blob/main/.github/affected-tests.json) lists what
imports cannot show. When a test reads another package's files, or builds a
command, add it under `inputs`. The
[`affected-tests` action](https://github.com/kenn-io/actions/tree/main/affected-tests)
explains the format and how to audit it.

## Lint & Format

```bash
# Format code
make fmt

# Run linter (builds the pinned golangci-lint with Kit's plugin; needs git)
make lint

# Check for issues
go vet ./...
```

## Profile Web UI search

Inspect the `Server-Timing` headers on successful `/api/v1/explore` responses in
browser developer tools. Failed requests may contain only the phases completed
before the error. Durations are milliseconds:

| Metric | Work measured |
| --- | --- |
| `candidates` | Resolve the search candidate pool, including the search phases below |
| `lexical` | Count full-text matches and fetch bounded, ranked message IDs |
| `embedding` | Embed the semantic or hybrid query |
| `retrieval` | Retrieve vector or fused results; `desc` names the accelerator path |
| `projection` | Build result rows from the analytical cache |
| `identities` | Hydrate identity matches for the returned rows |

The `candidates` duration includes `lexical`, `embedding`, and `retrieval` work;
do not add those subphases to it. A reused semantic candidate snapshot skips
embedding and retrieval, so those metrics are absent. Group requests to
`/api/v1/explore/groups` report `grouping` for the analytical aggregation.

Run the synthetic HTTP benchmark to measure candidate resolution through the
real SQLite full-text index and DuckDB result projection:

```bash
go test -tags 'fts5 sqlite_vec' ./internal/api -run '^$' \
  -bench '^BenchmarkExploreFullText$' -benchtime=3x -count=3 -benchmem
```

It creates an isolated 20,000-message archive and measures rare, common, and
candidate-limited queries. Setup and a warm-up request are excluded. Compare
the same fixture and machine before and after a change; these timings do not
predict latency on a larger archive.

For analytical grouping and domain drill-downs, build the larger synthetic
cache once in an empty scratch directory, then reuse it:

```bash
explore_bench_root=$(mktemp -d)
go test -tags 'fts5 sqlite_vec' ./internal/query/analytics -run '^$' \
  -bench '^BenchmarkExploreScaleBuild$' -benchtime=1x \
  -args -relationship-bench-root="$explore_bench_root"
go test -tags 'fts5 sqlite_vec' ./internal/query/analytics -run '^$' \
  -bench '^BenchmarkExploreScaleQueries$' -benchtime=4x \
  -args -relationship-bench-root="$explore_bench_root"
```

This fixture has 2,562,000 messages and 71,486 people. The query benchmark
reports the first request and the median of later requests separately. It uses
the default interactive memory limit, which follows available memory; DuckDB can
spill work to temporary disk. Add `-relationship-bench-memory=512MB` for
comparable runs.
Add `-relationship-bench-memory=8GB` for diagnostic comparisons with older
queries that exceed that limit. Add
`-relationship-bench-profile` to write DuckDB operator profiles into the scratch
directory. Run timing comparisons without other heavy workloads, and retain
the same memory limit and thread settings. This fixture uses uniform senders
and one chat roster; it does not model real participant skew or attachments.

To separate local vector retrieval from embedding-provider latency, run:

```bash
go test -tags 'fts5 sqlite_vec' ./internal/vector/sqlitevec -run '^$' \
  -bench '^BenchmarkVectorRetrieval$' -benchtime=3x -count=3 -benchmem
```

This benchmark uses 100,000 synthetic messages with one 64-dimensional vector
each. It measures exact semantic retrieval and rare/common hybrid retrieval,
without an accelerator, embedding calls, or HTTP result projection. Use the
request timing headers to determine which phase needs attention on a real
archive before comparing it with this narrower benchmark.

### SQLite metadata substring search

Compare indexed candidates with the historical scan on one generated
20,000-message archive:

```bash
go test -tags 'fts5 sqlite_vec' ./internal/query -run '^$' \
  -bench '^BenchmarkMetadataSubstring$' -benchtime=3x -count=3 -benchmem
```

Setup and index maintenance are excluded. The benchmark covers rare subject,
participant, and recipient-name matches, common terms, short terms, and
common-term narrow-date counts. The scoped case keeps the existing date query
path. Use the same machine and corpus for comparisons; these numbers
do not predict latency on a larger archive.

The built-in fuzz target compares ordered pages, exact counts, and stats with
the original substring predicate over generated metadata:

```bash
go test -tags 'fts5 sqlite_vec' ./internal/query -run '^$' \
  -fuzz '^FuzzMetadataSearchParity$' -fuzztime=30s -parallel=2
```

### Synthetic filename discovery measurements

Use generated metadata to compare the Directory verifier and bounded filename
suggestions without a private archive:

```bash
go test -tags 'fts5 sqlite_vec' ./internal/api \
  -run '^TestFilenameDiscoverySyntheticRecall$' -count=1
go test -tags 'fts5 sqlite_vec' ./internal/namematch -run '^$' \
  -bench '^BenchmarkDirectoryVerifier$' -benchmem -count=3
go test -tags 'fts5 sqlite_vec sqlite_dbstat' ./internal/api -run '^$' \
  -bench '^BenchmarkFilenameDiscovery$' -benchtime=3x -benchmem -count=3
```

The existing native-driver `sqlite_dbstat` diagnostic tag enables physical
projection table and index page-byte measurement. Ordinary correctness and
shipped builds retain their usual tags. The filename benchmark uses durable
SQLite at 1k, 10k and 100k generated names plus one 512-rune filename, with 64
synthetic identities bound to one person. Exact, typo, short-prefix, no-hit,
dense-collision, restrictive-empty, maximum-name and 64-person cases share the
same fixture and policy.

Indexed timings cover in-process HTTP dispatch and response decoding. The
exhaustive baseline scans the same fixture's filename metadata in memory,
applies the same policy and sorts results; it is test-only and excludes HTTP
overhead. Setup and warmup are outside request timings. Separate metrics report
durable bootstrap, one journaled rename, one idle maintenance batch, physical
index bytes, posting rows, admitted/verified IDs, returned rows, recall, and
missing matches for limited results. Repeated short samples characterize this
synthetic workload; they do not predict every archive or impose latency
thresholds on correctness tests. Complete results must equal the exhaustive
oracle within the requested output limit; limited results report their missing
output and candidate-pool matches explicitly.

Run the recall test with `MSGVAULT_TEST_DB` set to a disposable PostgreSQL test
database for backend parity. Existing native query-plan tests exercise indexed
posting seeks and bounded authority/provenance reads on both backends.

## MCP memory measurements

`TestMCPMemory` guards the retained Go heap of a `msgvault mcp` process. It
samples two fresh child processes, because the package caches tool catalogs and
resolved SDK schemas for reuse:

- `startup`: package initialization, before a server exists.
- `initialized`: a server after `initialize` and `tools/list` over OS pipes,
  with every backend a daemon-backed stdio proxy can enable. The backends are
  empty stand-ins; neither sample opens an archive or calls a tool.

Each sample must keep less than 64 MiB of Go heap after garbage collection.
The budget catches eager construction of tool catalogs, which retained over
300 MiB in v0.20.0, without setting a startup-time target. If you add a catalog
capability, enable it in `daemonProxyMemoryOptions`; the test fails until you do.

Run the guard and the allocation benchmarks:

```bash
go test -tags 'fts5 sqlite_vec' ./internal/mcp -run '^TestMCPMemory$' -count=1 -v
go test -tags 'fts5 sqlite_vec' ./internal/mcp -run '^$' \
  -bench '^BenchmarkOperationCatalogMemory$' -benchtime=3x -benchmem
```

The `cold` benchmark builds one catalog, `cached` looks it up again, and
`server` constructs a server with warmed caches, as the stateless HTTP listener
does for each request. Benchmark bytes are allocations, not retained heap.

To profile one phase, run the child test directly so the profile covers the
measured process rather than the parent:

```bash
MSGVAULT_MCP_MEMORY_PHASE=initialized go test -tags 'fts5 sqlite_vec' ./internal/mcp \
  -run '^TestMCPMemoryChild$' -count=1 -v -memprofile=/tmp/mcp.heap
go tool pprof -top -inuse_space /tmp/mcp.heap
```

`HeapAlloc` is live Go heap; `TotalAlloc` counts cumulative allocation. Neither
includes native allocations or executable mappings. Linux RSS and the macOS
`top` MEM column (physical footprint, which includes compressed memory) measure
different things, so do not compare them directly with Go heap figures.

For several simultaneous clients, see [transport selection](usage/chat.md#choose-a-transport-for-concurrent-sessions).

## Evaluate search quality

Use [`msgvault eval`](cli-reference.md#eval) to compare keyword, semantic, and
hybrid results against queries and relevance ratings you supply. Keep the
archive, topics, and ratings the same when comparing runs. The command reports
ranking quality and query timings; it does not create the ratings for you.

## vCard registry maintenance

The lossless vCard 2.1/3.0/4.0 codec vendors the IANA vCard Elements registry
under `internal/vcard/registry/data`. Registry checks are deliberate networked
maintenance commands, not ordinary CI steps:

```bash
# Report whether the upstream registry differs from the vendored snapshot.
make vcard-registry-check

# Fetch, validate, and atomically update the snapshot for review.
make vcard-registry-update
```

The codec preserves ordered properties, source spelling, parameter quoting,
unknown extensions, and raw values. Keep new registry elements covered by an
explicit handling declaration so an upstream addition cannot be silently
ignored.

## API schema version maintenance

Leave `APISchemaVersion` in `internal/api/openapi.go` alone for an additive change: a new route,
optional parameter, or response field, or a behavior change that keeps what existing routes and
fields mean. A newer CLI can then connect to an older server that reports the same version but
lacks the addition, so a new command fails there and a new parameter is ignored.

Bump the version only when:

- **The change breaks existing clients: take the next major.** Examples are a removed or renamed
  route or field, a new required input, a changed type, or a change in what an existing route or
  field means, even if the schema stays the same. Only a major bump makes an older CLI
  refuse the newer server.
- **The change is additive, but an older server would widen results or actions: take the next
  minor.** For example, an older server that ignores a new filter returns or changes more than the
  user asked for. The CLI then refuses servers that report an older version.

CI detects neither a missing major bump for a breaking change nor a missing minor bump for a change
an older server would widen results or actions for, such as a new filter. Review must check both.

With each bump, add the marker path the test prints under `internal/api/testdata/api-version-contracts/`,
with a one-line summary. Replace `<summary-sha256>` with `printf '%s' 'Your summary' | sha256sum | cut -d ' ' -f 1`.
The suffix identifies the marker; the test does not check it against the summary.
If the API changes again before the bump lands, rename the new marker to match the digest the test prints.
Keep every base marker, even when the API changes under the same version.
If another change has taken your version on the base, take
the next one of the same kind, even if the test suggests the next minor, and move feature minimums
introduced by your change.

The contract test skips locally when the base is unavailable and fails in CI.
If the main branch is on `upstream`, fetch it and set the base before testing:

```bash
git fetch upstream main
export MSGVAULT_API_CONTRACT_BASE="$(git merge-base HEAD upstream/main)"
```

## Archive schema version maintenance

`internal/store/schema_version.go` owns `store.SchemaVersion`, the monotonic
integer for required main archive schema work. Increase it whenever the main
archive schema changes, including indexes, or a required data migration changes.
Embedded readers require an exact version match. Once an archive is migrated to
a higher version, applications using an older `pkg/archive` must upgrade too,
even if the schema change only added an index.

Filename suggestions require archive schema version 6 and API schema 3.15.
Version 6 creates empty projection tables;
background maintenance establishes readiness separately. Schema migration does
not scan attachments or populate the index, and suggestion requests never
perform setup or backfill. Embedded readers require completed version-6 setup.

Conversation-aware search requires version 56. Setup initializes policy for
existing chats using saved settings, with automatic classification disabled
when no settings exist. A failed bootstrap leaves the previous schema version
in place so runtime readers require setup to finish. Later setup calls also
refresh policy for activity that aged out while the archive was offline.

`TestSchemaVersionContract` hashes the schema and migration ledger a fresh archive
gets on each backend, plus the legacy column statements only older archives run,
and fails until the version moves; its message gives the digest to append.
Append entries for the new version to both `schemaContractDigests` and
`schemaContractPostgresDigests`; keep earlier entries unchanged. The SQLite lane
also requires a PostgreSQL entry. Obtain that digest by running the store tests
with `MSGVAULT_TEST_DB` set to a PostgreSQL URL. Without local PostgreSQL, use the digest from the CI
PostgreSQL lane's failure log, append it, and rerun CI to verify it.

A data-only repair that runs outside the migration ledger leaves both digests
alone, so bump the version by hand for one. SQLite and PostgreSQL use the
`schema_version` key in `archive_metadata`. `InitSchemaContext` refuses future
versions before DDL and stamps this version only after its required steps succeed,
using the caller's context. Keep optional and best-effort maintenance behavior separate from that
completion guarantee.
On an older archive, the daemon can serve reads after runtime prerequisites finish while secondary indexes and resumable projections finish in the background. Responses to requests that start before the schema upgrade finishes carry the header `X-Msgvault-Archive-Upgrade: pending`; it clears when the upgrade finishes, even if startup cache construction continues. Writes wait while an upgrade pass runs. If a pass fails before required uniqueness constraints and message attribution provenance are installed, writes stay paused until a retry installs them; after that, writes resume between retries, and the daemon retries every minute. Direct and embedded readers still require completed setup at the expected schema version.
In three paired starts upgrading a synthetic v0.22.0 schema-11 archive with one million email and chat messages to schema 57, median time to health was 246.98s on main and 23.14s with this change (maximum 273.57s and 45.99s). The first Messages API request, using each version’s browser page size, returned in a median of 276.84s and 33.19s after startup (maximum 295.50s and 61.40s). Median upgrade completion was 246.98s and 156.54s (maximum 273.57s and 191.35s).
Writer opens and daemon start on a current PostgreSQL archive skip the full initializer; `msgvault migrate` and setup run it in full.

The contract began in 0.22.0. Existing archives start at
`0`; successful initialization upgrades them to the binary's expected version.
The [CLI reference](cli-reference.md#schema-version) owns the probe contract,
and [Setup](setup.md#migrate-before-replacing-the-executable) owns the operator
upgrade procedure.

## Code Conventions

- **Web UI**: Svelte with TypeScript, generated OpenAPI types, and components
  from the shared UI toolkit
- **TUI**: Bubble Tea for model/update, lipgloss for styling
- **Database**: All DB operations through the `Store` struct (`internal/store`)
  or a repository package built on `Store.Core()`. `internal/store/carddavrepo`
  owns transactions that touch only CardDAV tables, and `internal/store/activityrepo`
  owns activity projection. Keep Store from importing either, or every edit there
  rebuilds Store and its callers again. Statements that both sides run belong in
  `internal/store/carddavrecord` and `internal/store/activityrecord` and take the
  caller's transaction.
- **Error handling**: Return `error`, wrap with context via `fmt.Errorf`
- **Tests**: Table-driven tests
- **Cancellation**: Context-based cancellation for long operations
- **Encoding**: Charset detection via `gogs/chardet`, conversion via `golang.org/x/text/encoding`

### API operation authorization

List every new `/api/v1/` operation in `internal/api/operation_policy.go`.
`TestEveryAPIV1OperationIsClassified` walks the registered client OpenAPI
document, including hidden CLI routes, and rejects missing or stale entries.

An empty entry (`{}`) means owner-only. Set a flag only when the handler
already enforces that credential's limits:

- `AgentReadPermission` admits agent grants through the grant-aware read path,
  which filters results to the grant's sources.
- `Delegated` admits agent grants to handlers that check the selected
  resources themselves.
- `RemoteRead` and `RemoteCollectionsWrite` admit remote clients under the
  remote CLI contract. Collection writes also need `collections_write` on the
  client.

Unlisted operations are owner-only. Keep operations that mix actions, targets
or senders owner-only until their handlers check each of those.

### Cron schedule parsing

Parse every cron schedule with `cronexpr.Parser` (`go-cron` with five fields
and `DowOrDom`). Use `go-cron`'s grammar and run times as they are; do not add
parser rules, pre-checks, or daylight-saving workarounds. The only exception is
the comma-only field check in `ValidateCronExpr`; delete it if `go-cron` starts
rejecting those fields.

`web/src/lib/settings/cron.ts` mirrors `go-cron` and nothing else, and
`web/src/lib/settings/cron-corpus.json` holds both parsers to the same answers.
When `go-cron` changes, record its behaviour in the corpus first, then update
the browser parser to match. Never change the corpus to fit the browser parser.

## SQL Guidelines

- **Never use `SELECT DISTINCT` with JOINs**: use `EXISTS` subqueries instead (semi-joins).
  `EXISTS` is faster (stops at first match) and avoids duplicates at the source.
- **Never JOIN or scan `message_bodies`** in list, aggregate, or search queries:
  access it by direct primary-key lookup (`WHERE message_id = ?`) for one
  message's details. Use FTS5 (`messages_fts`) for text search; if unavailable,
  search `subject` and `snippet` only.

Instead of:

```sql
SELECT DISTINCT m.id FROM messages m
JOIN message_recipients mr ON mr.message_id = m.id
WHERE mr.recipient_type = 'from' AND ...
```

Use:

```sql
SELECT m.id FROM messages m
WHERE EXISTS (
    SELECT 1 FROM message_recipients mr
    WHERE mr.message_id = m.id
      AND mr.recipient_type = 'from' AND ...
)
```

## Dependencies

| Library | Purpose |
|---|---|
| `svelte` | Embedded analytical Web UI |
| `orval` | Typed browser API client generation |
| `cobra` | CLI framework |
| `charm.land/bubbletea/v2` | TUI framework |
| `charm.land/lipgloss/v2` | TUI styling |
| `mattn/go-sqlite3` | SQLite with CGO (FTS5) |
| `duckdb/duckdb-go/v2` | DuckDB driver for Parquet |
| `hegel.dev/go/hegel` | Property generation and shrinking for Go tests |
| `go.kenn.io/go2tla` | Lock checks in Go tests |
| `gogs/chardet` | Character set detection |
| `golang.org/x/text` | Text encoding conversion |

## Documentation

The site has three reading levels: the product overview at `/`, the archive
lifecycle at `/guide/`, and task guides and references at `/docs/`. Keep
technical setup and command details in the documentation tier.

From the repository root:

```bash
make docs-install
make docs-build
make docs-check
```

`make docs-check` validates Markdown, builds the real site with its asset
branches, and checks pages, links, metadata, and redirects. Use `make docs-serve`
to inspect the complete site at `http://127.0.0.1:8000`.

See the [documentation contributor guide](https://github.com/kenn-io/msgvault/blob/main/docs/README.md)
for content ownership, historical designs, and media maintenance.

## Community

Join the [msgvault Discord server](https://discord.gg/fDnmxB8Wkq) to discuss development, ask questions, or share feedback.

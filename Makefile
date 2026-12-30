# CI can retry acquisition commands inside mixed build/test recipes.
DOWNLOAD_RETRY ?=

# Makefile for msgvault

.DEFAULT_GOAL := help

VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
COMMIT := $(shell git rev-parse HEAD 2>/dev/null || echo "unknown")
BUILD_DATE := $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")

# Public PostHog ingest key for anonymous telemetry. Builds without it, such as
# plain `go build` and `go test`, send no telemetry.
POSTHOG_PROJECT_KEY ?= phc_AzHd9YvuHR7M5poKzC6eW654d3SgKyBdoQPuwkWhimUf

# Who distributes the binary; telemetry reports it too. Empty for source
# builds and "kenn" for official direct downloads, which both replace
# themselves. A package manager such as homebrew makes `msgvault update`
# refuse and point at that package manager.
DISTRIBUTION ?=

# Recursive so a target-specific DISTRIBUTION, as in `homebrew`, takes effect.
LDFLAGS = -X go.kenn.io/msgvault/cmd/msgvault/cmd.Version=$(VERSION) \
          -X go.kenn.io/msgvault/cmd/msgvault/cmd.Commit=$(COMMIT) \
          -X go.kenn.io/msgvault/cmd/msgvault/cmd.BuildDate=$(BUILD_DATE) \
          -X go.kenn.io/msgvault/cmd/msgvault/cmd.Distribution=$(DISTRIBUTION) \
          -X go.kenn.io/kit/telemetry/posthog.distribution=$(DISTRIBUTION) \
          -X go.kenn.io/kit/telemetry/posthog.projectKey=$(POSTHOG_PROJECT_KEY)

LDFLAGS_RELEASE = $(LDFLAGS) -s -w

# Default build tags applied to every go build/test/bench invocation.
# - fts5: enable the SQLite FTS5 full-text search extension
# - sqlite_vec: enable the sqlite-vec extension for vector search
BUILD_TAGS := fts5 sqlite_vec
TEST_TIMEOUT := 60m
# Run go test through gotestsum. It records the test2json events in
# gotestsum/<suite>.json, which CI uploads as an artifact. Failed tests are not
# rerun: a rerun alone would pass a test that fails only in some orders.
# Tests run in random order. The post-run command prints each package's seed,
# which gotestsum otherwise shows only for failed packages.
# Usage: $(call gotestsum,<suite>,<packages>,<go test flags>)
gotestsum = go tool gotestsum --format pkgname-and-test-fails --format-icons text \
	--jsonfile gotestsum/$(1).json --rerun-fails=0 \
	--post-run-command "sed -n /-test.shuffle/p gotestsum/$(1).json" \
	--packages "$(2)" -- -shuffle=on $(3)

# Cap on test binaries the PostgreSQL lanes run at once. go test defaults -p
# to the host CPU count, and every PostgreSQL-backed test binary opens its own
# connections: an admin handle of three (one pinned for the life of the binary
# to hold its template database's ownership lock, see
# internal/testutil/pg_template.go) plus the store under test. Nothing budgets
# across binaries, so on a wide runner `go test ./...` starts every PostgreSQL
# package together and the sum exceeds a stock server's 100 connections
# ("sorry, too many clients already") and its lock table ("out of shared
# memory"). Four is the GitHub-hosted profile these lanes were tuned on. The
# pgvector lane in .github/workflows/ci.yml carries the same value inline.
PG_TEST_PARALLEL ?= 4

# CI runs these packages as shards. The *-unsharded targets run all remaining
# packages.
SHARDED_TEST_PKGS := ./cmd/msgvault/cmd ./internal/cachebuild ./internal/store ./internal/api
TEST_SHARDS ?= 4
TEST_PROFILE ?= auto
# Only the automatic SQLite profile adds query and overlaps package jobs.
SQLITE_SHARDED_TEST_PKGS := $(sort $(SHARDED_TEST_PKGS) ./internal/query ./internal/query/analytics)
SQLITE_SHARD_TARGETS := $(addprefix test-sqlite-shard/,$(SQLITE_SHARDED_TEST_PKGS))
# fastgcl builds custom-gcl: golangci-lint with Kit's plugin and a faster engine.
# .custom-gcl.yml pins the golangci-lint version, and each fastgcl release
# supports exactly one, so update both together.
FASTGCL_VERSION := v0.0.6
GOVULNCHECK_VERSION ?= v1.7.0
HUMA_CHECK_VERSION := v0.48.4
CI_TOOLS_BIN := $(shell git rev-parse --path-format=absolute --git-path ci-tools/bin)
GOEXE := $(shell go env GOEXE)
CUSTOM_GCL_BIN := $(CI_TOOLS_BIN)/custom-gcl$(GOEXE)
GOVULNCHECK_BIN := $(CI_TOOLS_BIN)/govulncheck

# Compile without absolute source paths so every checkout and worktree shares
# one Go build cache instead of each compiling its own copy of every package.
# Read `go env` first so flags saved with `go env -w GOFLAGS=...` survive the
# export. GOFLAGS=-trimpath=false opts out. Debuggers need a source mapping:
# docs/development.md#share-the-go-build-cache-across-worktrees.
ifeq ($(origin GOFLAGS),undefined)
GOFLAGS := $(shell go env GOFLAGS)
endif
ifeq ($(filter -trimpath -trimpath=%,$(GOFLAGS)),)
override GOFLAGS += -trimpath
endif
export GOFLAGS

# Build tags for the PostgreSQL test lane (test-pg). Must be the full build set:
# pgvector gates the vector-on-PG code paths (//go:build pgvector), and sqlite_vec
# is required too because several tests are gated on BOTH tags
# (//go:build sqlite_vec && pgvector) — the pgvector<->sqlitevec parity test
# (internal/vector/pgvector/parity_test.go) and the PG command-wiring tests
# (cmd/msgvault/cmd/{serve_vector_pg,embed_pg,search_vector_pg,embed_vector_pg}_test.go).
# Omitting sqlite_vec compiles those out and the target gives false confidence.
PG_TEST_TAGS := fts5 sqlite_vec pgvector

# The only packages that build a different test binary under BUILD_TAGS than
# under PG_TEST_TAGS. That is not just the packages carrying pgvector-gated
# files: a package whose own sources are identical still links different code
# when something in its dependency closure changed, so this is the reverse
# dependency closure of the tag-sensitive packages, not the tag-sensitive
# packages themselves. Every package outside this set compiles byte-identically
# in both configurations, so test-pg-both runs just these in the shipped-build
# configuration. Verified by `make pg-shipped-only-check`, which re-derives the
# closure from `go list`.
NOCGO_LINT_PKGS := ./pkg/archive/... ./pkg/mcp/... ./internal/postgresprofile/... ./internal/sqliteutil/... ./internal/duckdbutil/... ./internal/muesli/...
PG_SHIPPED_ONLY_PKGS := \
	./cmd/msgvault \
	./cmd/msgvault/cmd \
	./internal/accountops \
	./internal/activity \
	./internal/agentguide/gen \
	./internal/api \
	./internal/api/apitest \
	./internal/api/directory \
	./internal/api/mediasearch \
	./internal/api/openapitest \
	./internal/api/operationhistory \
	./internal/api/queryapi \
	./internal/api/taskbackend \
	./internal/apiimport \
	./internal/attachmentstore \
	./internal/attachmentverify \
	./internal/backupapp \
	./internal/backupcmd \
	./internal/beeper \
	./internal/beeper/bridge \
	./internal/beepercmd \
	./internal/bland \
	./internal/cachebuild \
	./internal/calcontrol \
	./internal/caldav \
	./internal/callsync \
	./internal/calsync \
	./internal/carddav \
	./internal/chatresume \
	./internal/chatsync \
	./internal/chatwoot \
	./internal/circleback \
	./internal/cliarchive \
	./internal/cliauth \
	./internal/cliscope \
	./internal/collectionops \
	./internal/config \
	./internal/daemonanalytics \
	./internal/daemonclient \
	./internal/dedup \
	./internal/dedupcmd \
	./internal/deletion \
	./internal/deletioncmd \
	./internal/discord \
	./internal/discordexport \
	./internal/emailpush \
	./internal/enrichmentcmd \
	./internal/evalcmd \
	./internal/evalcmd/evaltest \
	./internal/export \
	./internal/fakevault \
	./internal/fbmessenger \
	./internal/feeds \
	./internal/filemeta \
	./internal/gcal \
	./internal/githubsync \
	./internal/gmail \
	./internal/gmail/inventory \
	./internal/googlechat \
	./internal/granola \
	./internal/gvoice \
	./internal/hex \
	./internal/identitycmd \
	./internal/identitycmd/identitytest \
	./internal/identityops \
	./internal/imap \
	./internal/imapsync \
	./internal/imazingcsv \
	./internal/imessage \
	./internal/importcmd \
	./internal/importer \
	./internal/importer/mboxzip \
	./internal/inline \
	./internal/kataevidence \
	./internal/kataissues \
	./internal/line \
	./internal/linkedin \
	./internal/loops \
	./internal/loops/freshness \
	./internal/matrix \
	./internal/mcp \
	./internal/mcp/download \
	./internal/mcp/mcptest \
	./internal/mcp/messages \
	./internal/mcp/readermarks \
	./internal/mcp/searchapi \
	./internal/mcpevents \
	./internal/mediadelivery \
	./internal/mediapurge \
	./internal/mediasubmit \
	./internal/meetingarchive \
	./internal/meetingidentity \
	./internal/meetingimport \
	./internal/meetingsync \
	./internal/messageimport \
	./internal/meta \
	./internal/mscalendar \
	./internal/mscontacts \
	./internal/msmail \
	./internal/muesli \
	./internal/notionmeetings \
	./internal/oauth \
	./internal/omi \
	./internal/packcompat \
	./internal/parcelsync \
	./internal/peoplebrowser \
	./internal/peoplesweep \
	./internal/personenrichment \
	./internal/personenrollment \
	./internal/personmatchworker \
	./internal/personnetwork \
	./internal/personscope \
	./internal/personscope/resolver \
	./internal/plaud \
	./internal/pocket \
	./internal/postgresprofile \
	./internal/profilecmd \
	./internal/provideridentity \
	./internal/query \
	./internal/query/analytics \
	./internal/query/bodycontext \
	./internal/query/querytest \
	./internal/query/querydialect \
	./internal/recordingref \
	./internal/reddit \
	./internal/rederive \
	./internal/remoteimage \
	./internal/repaircmd \
	./internal/roomretention \
	./internal/savedview \
	./internal/scheduler \
	./internal/scheduler/applejob \
	./internal/scheduler/attachmentjobs \
	./internal/scheduler/daemonjobs \
	./internal/scheduler/enrichmentjob \
	./internal/scheduler/pushsync \
	./internal/scheduler/syncattempt \
	./internal/signalandroid \
	./internal/signalexport \
	./internal/slack \
	./internal/sourceops \
	./internal/store \
	./internal/store/activityrepo \
	./internal/store/carddavrepo \
	./internal/store/carddavtest \
	./internal/store/chatdedup \
	./internal/store/conversationtest \
	./internal/store/directorytest \
	./internal/store/enrichment \
	./internal/store/icalendartest \
	./internal/store/identitytest \
	./internal/store/indextest \
	./internal/store/messagetest \
	./internal/store/rawmessage \
	./internal/store/sourcetest \
	./internal/store/packcatalog \
	./internal/store/savedcontact \
	./internal/store/searchoperators \
	./internal/store/storerecords \
	./internal/store/subsetcopy \
	./internal/store/sweep \
	./internal/store/syncstatus \
	./internal/store/valuetest \
	./internal/store/visibility \
	./internal/timeline \
	./internal/sync \
	./internal/synccmd \
	./internal/synctechsms \
	./internal/teams \
	./internal/telegram \
	./internal/telegramsync \
	./internal/telemetry \
	./internal/testutil \
	./internal/testutil/brieftest \
	./internal/testutil/cachetest \
	./internal/testutil/activityfixture \
	./internal/testutil/carddavfixture \
	./internal/testutil/clitest \
	./internal/testutil/enrichmenttest \
	./internal/testutil/gmailtest \
	./internal/testutil/imaptest \
	./internal/testutil/mediafixture \
	./internal/testutil/packfixture \
	./internal/testutil/storetest \
	./internal/testutil/msginspect \
	./internal/textimport \
	./internal/textutil \
	./internal/tiktokexport \
	./internal/tui \
	./internal/tui/actions \
	./internal/tui/contactform \
	./internal/tui/daemonsettings \
	./internal/tui/directory \
	./internal/tui/relationship \
	./internal/tui/render \
	./internal/tui/settings \
	./internal/tui/tuitest \
	./internal/twenty \
	./internal/twilio \
	./internal/update \
	./internal/vcardmap \
	./internal/vector/chunkmatch \
	./internal/vector/embed \
	./internal/vector/embeddingstatus \
	./internal/vector/hybrid \
	./internal/vector/internal/vectortest \
	./internal/vector/personsearch \
	./internal/vector/pgvector \
	./internal/vector/sqlitevec \
	./internal/vector/visual \
	./internal/weechat \
	./internal/whatsapp \
	./internal/xarchive \
	./pkg/archive \
	./pkg/mcp \
	./scripts \
	./scripts/contextual-retrieval-eval \
	./scripts/meeting-fixture \
	./scripts/smoke-fixture

OPENAPI_ARTIFACTS := api/openapi.yaml pkg/client/openapi.yaml pkg/client/generated
WEB_INSTALL_STAMP := web/node_modules/.msgvault-install-stamp

# Keep golangci-lint results scoped to this git worktree. Its cache can contain
# absolute source paths, so sharing the default user cache across worktrees can
# replay diagnostics for deleted worktree paths.
DEFAULT_GOLANGCI_LINT_CACHE := $(shell git rev-parse --path-format=absolute --git-path golangci-lint-cache)
GOLANGCI_LINT_CACHE ?= $(DEFAULT_GOLANGCI_LINT_CACHE)
export GOLANGCI_LINT_CACHE

# golangci-lint's runner lock lives under os.TempDir(), independently of its
# analysis cache. Keep that lock worktree-local too, so linked worktrees do not
# serialize one another while duplicate runners in one worktree can wait.
GOLANGCI_LINT_TMP ?= $(GOLANGCI_LINT_CACHE)/tmp

.PHONY: build build-release homebrew install clean test test-unsharded test-shards test-v test-pg test-pg-shipped test-pg-shipped-unsharded test-pg-packages test-pg-both pg-shipped-only-check require-test-db fmt lint-tools custom-gcl lint lint-ci lint-ci-golangci vuln-tools vulncheck tidy openapi api-generate openapi-check api-check web-install web-generate web-check web-test web-browser-install web-test-browser web-e2e web-build web-embed web-assets-check smoke-web-release shootout run-shootout install-hooks bench vcard-registry-check vcard-registry-update docs-install docs-build docs-serve docs-check docs-fixture-test docs-fixture-check docs-fixture-smoke docs-web-screenshots docs-screenshots docs-assets-branch docs-generated-assets-branch help

.PHONY: agent-guide agent-guide-check

# Generate the tool table in the published guide embedded by the CLI.
agent-guide:
	go run -tags "$(BUILD_TAGS)" ./internal/agentguide/gen

agent-guide-check:
	go run -tags "$(BUILD_TAGS)" ./internal/agentguide/gen -check

# Build the binary (debug)
build: web-embed
ifeq ($(shell go env GOOS),linux)
	CGO_ENABLED=0 go build -trimpath -buildvcs=false -o msgvault-codex-bridge ./cmd/msgvault-codex-bridge
	chmod 755 msgvault-codex-bridge
	@bridge_digest=$$(sha256sum msgvault-codex-bridge | cut -d' ' -f1); \
		CGO_ENABLED=1 go build -tags "$(BUILD_TAGS)" -ldflags="$(LDFLAGS) -X go.kenn.io/msgvault/internal/peoplesweep.codexBridgeSHA256=$$bridge_digest" -o msgvault$(GOEXE) ./cmd/msgvault
else
	CGO_ENABLED=1 go build -tags "$(BUILD_TAGS)" -ldflags="$(LDFLAGS)" -o msgvault$(GOEXE) ./cmd/msgvault
endif
	@chmod +x msgvault$(GOEXE)

# Build with optimizations (release)
build-release: web-embed
ifeq ($(shell go env GOOS),linux)
	CGO_ENABLED=0 go build -trimpath -buildvcs=false -o msgvault-codex-bridge ./cmd/msgvault-codex-bridge
	chmod 755 msgvault-codex-bridge
	@bridge_digest=$$(sha256sum msgvault-codex-bridge | cut -d' ' -f1); \
		CGO_ENABLED=1 go build -tags "$(BUILD_TAGS)" -ldflags="$(LDFLAGS_RELEASE) -X go.kenn.io/msgvault/internal/peoplesweep.codexBridgeSHA256=$$bridge_digest" -trimpath -o msgvault$(GOEXE) ./cmd/msgvault
else
	CGO_ENABLED=1 go build -tags "$(BUILD_TAGS)" -ldflags="$(LDFLAGS_RELEASE)" -trimpath -o msgvault$(GOEXE) ./cmd/msgvault
endif
	@chmod +x msgvault$(GOEXE)

# Build the binary a Homebrew formula installs, into $(BINDIR). This is the
# normal build plus DISTRIBUTION=homebrew, so the binary defers upgrades to
# `brew upgrade msgvault`. duckdb_use_lib links Homebrew's libduckdb instead of
# the bundled static library; CGO_CFLAGS and CGO_LDFLAGS from the environment
# locate it and, where the system lacks it, sqlite3.h.
BINDIR ?= bin
HOMEBREW_BUILD_TAGS := $(BUILD_TAGS) duckdb_use_lib

homebrew: DISTRIBUTION = homebrew
homebrew: web-embed
	@mkdir -p "$(BINDIR)"
ifeq ($(shell go env GOOS),linux)
	CGO_ENABLED=0 go build -trimpath -buildvcs=false -o "$(BINDIR)/msgvault-codex-bridge" ./cmd/msgvault-codex-bridge
	chmod 755 "$(BINDIR)/msgvault-codex-bridge"
	@bridge_digest=$$(sha256sum "$(BINDIR)/msgvault-codex-bridge" | cut -d' ' -f1); \
		CGO_ENABLED=1 go build -trimpath -buildvcs=false -tags "$(HOMEBREW_BUILD_TAGS)" -ldflags="$(LDFLAGS) -X go.kenn.io/msgvault/internal/peoplesweep.codexBridgeSHA256=$$bridge_digest" -o "$(BINDIR)/msgvault$(GOEXE)" ./cmd/msgvault
else
	CGO_ENABLED=1 go build -trimpath -buildvcs=false -tags "$(HOMEBREW_BUILD_TAGS)" -ldflags="$(LDFLAGS)" -o "$(BINDIR)/msgvault$(GOEXE)" ./cmd/msgvault
endif

# Install to ~/.local/bin, $GOBIN, or $GOPATH/bin
install: build
	@set -e; if [ -d "$(HOME)/.local/bin" ]; then \
		INSTALL_DIR="$(HOME)/.local/bin"; \
	else \
		INSTALL_DIR="$${GOBIN:-$$(go env GOBIN)}"; \
		if [ -z "$$INSTALL_DIR" ]; then \
			GOPATH_FIRST="$$(go env GOPATH | cut -d: -f1)"; \
			INSTALL_DIR="$$GOPATH_FIRST/bin"; \
		fi; \
		mkdir -p "$$INSTALL_DIR"; \
	fi; \
	dest="$$INSTALL_DIR/msgvault$(GOEXE)"; \
	if [ -d "$$dest" ]; then echo "Cannot install: $$dest is a directory" >&2; exit 1; fi; \
	echo "Installing to $$dest"; \
	install -m 755 msgvault$(GOEXE) "$$dest"; \
	if [ "$$(go env GOOS)" = linux ]; then install -m 755 msgvault-codex-bridge "$$INSTALL_DIR/msgvault-codex-bridge"; fi

# Clean build artifacts
clean:
	rm -f msgvault msgvault.exe msgvault-codex-bridge mimeshootout
	rm -rf bin web/dist web/node_modules docs/.venv
	if [ -d internal/web/dist ]; then find internal/web/dist -mindepth 1 -maxdepth 1 ! -name stub.html -exec rm -rf {} +; fi

# Scale the SQLite suite when both CPU and memory budgets allow it. An explicit
# TEST_SHARDS, a database URL, or TEST_PROFILE=standard keeps the existing layout.
test:
	@case "$(TEST_PROFILE)" in auto|standard) ;; *) echo "TEST_PROFILE must be auto or standard" >&2; exit 1 ;; esac; \
	shards=0; \
	if [ "$(TEST_PROFILE)" = auto ] && [ "$(origin TEST_SHARDS)" = file ] && [ -z "$(MSGVAULT_TEST_DB)" ]; then \
		profile=$$(go run ./scripts/test-resources -packages $(words $(SQLITE_SHARDED_TEST_PKGS))) || exit $$?; \
		set -- $$profile; shards=$$1; \
	fi; \
	if [ "$$shards" -gt 0 ]; then \
		echo "SQLite tests: concurrent packages, $$shards shards per large package"; \
		$(MAKE) -j$$(($(words $(SQLITE_SHARDED_TEST_PKGS)) + 1)) GOMAXPROCS=$$2 GOFLAGS="$(GOFLAGS) -p=1" \
			test-unsharded $(SQLITE_SHARD_TARGETS) SHARDED_TEST_PKGS="$(SQLITE_SHARDED_TEST_PKGS)" \
			TEST_SHARDS=$$shards TEST_REMAINDER_PARALLEL=$$3; \
	else \
		echo "Tests: standard package schedule, $(TEST_SHARDS) shards"; \
		$(MAKE) test-standard; \
	fi

.PHONY: install-scripts-check
install-scripts-check:
	GOOS= GOARCH= go tool kennlint install-scripts -check

.PHONY: test-install
test-install:
	$(call gotestsum,install,./scripts,-timeout $(TEST_TIMEOUT) -tags "$(BUILD_TAGS)" -run '^TestInstallPath$$' -count=1)

.PHONY: test-benchmark-first-start
test-benchmark-first-start:
	python3 -m unittest scripts/test_benchmark_first_start_upgrade.py

# Use an existing built binary when supplied, otherwise build the worktree CLI.
.PHONY: test-cli-e2e
test-cli-e2e:
	@if [ -z "$(MSGVAULT_E2E_BINARY)" ]; then $(MAKE) build; fi
	MSGVAULT_E2E_BINARY="$(if $(MSGVAULT_E2E_BINARY),$(MSGVAULT_E2E_BINARY),$(CURDIR)/msgvault$(GOEXE))" $(call gotestsum,cli-e2e,./cmd/msgvault/cmd,-timeout $(TEST_TIMEOUT) -tags "$(BUILD_TAGS)" -run '^(TestSearchDiscoverabilityBuiltCLI|TestInterruptedSyncCopiedCommandResumesCheckpoint|TestMailSetupIMAPRegistrationAndFirstImport)$$' -count=1)

.PHONY: test-standard $(SQLITE_SHARD_TARGETS)
test-standard:
	$(MAKE) test-unsharded
	$(MAKE) test-shards

# These explicit goals let make own job waiting and error propagation. The
# regular test-shards target remains sequential, including PostgreSQL callers.
$(SQLITE_SHARD_TARGETS): test-sqlite-shard/%:
	scripts/test-package-shards.sh $* $(TEST_SHARDS) "$(BUILD_TAGS)" $(TEST_TIMEOUT)

# Keeps one of several equal parts of a package list, such as TEST_PART=1/2, so
# that CI jobs can split it. scripts/test-package-shards.sh reads the same variable.
TEST_PART ?= 1/1
package_part = awk -v part="$(TEST_PART)" 'BEGIN { split(part, p, "/") } NR % p[2] == p[1] % p[2]'

# Everything except SHARDED_TEST_PKGS and any packages CI runs in other jobs.
# CI's test lane runs this alongside the sharded jobs; together they cover
# exactly what `make test` covers.
test-unsharded:
	@excluded=$$(go list $(SHARDED_TEST_PKGS) $(EXCLUDE_PKGS) | sed 's/^/-e /' | tr '\n' ' '); \
	$(call gotestsum,unsharded,$$(go list ./... | grep -vxF $$excluded | $(package_part)),-timeout $(TEST_TIMEOUT) $(if $(TEST_REMAINDER_PARALLEL),-p $(TEST_REMAINDER_PARALLEL),) -tags "$(BUILD_TAGS)")

# SHARDED_TEST_PKGS, each as TEST_SHARDS concurrent processes. Same binary,
# same tests, same per-package timeout; only the process boundary is new.
test-shards:
	@for pkg in $(SHARDED_TEST_PKGS); do \
		scripts/test-package-shards.sh $$pkg $(TEST_SHARDS) "$(BUILD_TAGS)" $(TEST_TIMEOUT) || exit 1; \
	done

# Run tests with verbose output
test-v:
	go test -timeout $(TEST_TIMEOUT) -tags "$(BUILD_TAGS)" -v ./...

# Run tests against PostgreSQL with the pgvector tag (set MSGVAULT_TEST_DB
# first). Needs a server with the vector extension available.
# Example: MSGVAULT_TEST_DB=postgres://user:pass@localhost:5432/db make test-pg
#
# CI does not run this target as-is: .github/workflows/ci.yml splits the same
# ground into test-pgvector (pgvector image, pgvector-tagged packages) and
# test-postgres and test-postgres-sharded (stock images, test-pg-shipped below).
# See docs/internal/PG_STATUS.md for the supported feature surface.
test-pg: require-test-db
	go test -timeout $(TEST_TIMEOUT) -p $(PG_TEST_PARALLEL) -tags "$(PG_TEST_TAGS)" ./...

# PostgreSQL-only library profile: no SQLite, DuckDB, or sqlite-vec driver.
.PHONY: test-pg-nocgo
test-pg-nocgo: require-test-db
	CGO_ENABLED=0 go build ./internal/store ./internal/query ./internal/slack ./internal/discord ./internal/api
	CGO_ENABLED=0 $(call gotestsum,pg-nocgo,./internal/postgresprofile ./pkg/archive ./pkg/mcp,-timeout $(TEST_TIMEOUT))

# Run the SHIPPED build's tests against PostgreSQL (set MSGVAULT_TEST_DB first).
# The released binary is built with BUILD_TAGS and no pgvector, so that build
# has to be exercised against a PostgreSQL archive too.
# CI splits this between the test-postgres remainder and test-postgres-sharded jobs.
#
# Run the unsharded remainder first, then the large packages as shards. The
# steps stay sequential here so at most TEST_SHARDS test processes share the
# configured PostgreSQL server; CI's API job shares its server with the cache builder.
test-pg-shipped: require-test-db
	$(MAKE) test-pg-shipped-unsharded
	$(MAKE) test-shards

# test-pg-shipped minus SHARDED_TEST_PKGS and any additional CI exclusions. It
# leaves out packages whose tests never look for a database; `make test` runs them.
test-pg-shipped-unsharded: require-test-db
	@excluded=$$(go list $(SHARDED_TEST_PKGS) $(EXCLUDE_PKGS) | sed 's/^/-e /' | tr '\n' ' '); \
	packages=$$(scripts/pg-test-packages.sh "$(BUILD_TAGS)") || exit 1; \
	$(call gotestsum,pg-shipped-unsharded,$$(echo "$$packages" | grep -vxF $$excluded | $(package_part)),-timeout $(TEST_TIMEOUT) -p $(PG_TEST_PARALLEL) -tags "$(BUILD_TAGS)")

test-pg-packages: require-test-db
	$(call gotestsum,pg-packages,$(PKGS),-timeout $(TEST_TIMEOUT) -p $(PG_TEST_PARALLEL) -tags "$(BUILD_TAGS)")

# Both PostgreSQL lanes' coverage in one pass.
#
# test-pg and test-pg-shipped differ only in the pgvector build tag, and that
# tag changes the test binary of just the packages in PG_SHIPPED_ONLY_PKGS. For
# every other package the two lanes compile a byte-identical test binary and run
# it against the same server with the same environment, so running both in full
# repeats roughly 1000s of work per round. This target runs test-pg in full and
# then only the packages the tag actually changes.
#
# Use this instead of running the two lanes back to back. Do NOT run
# test-pg-shipped's narrow half on its own and call PostgreSQL covered — the
# equivalence argument depends on the full pgvector lane having run on the same
# tree. pg-shipped-only-check re-derives the package set and fails if it drifts.
test-pg-both: require-test-db pg-shipped-only-check
	go test -timeout $(TEST_TIMEOUT) -p $(PG_TEST_PARALLEL) -tags "$(PG_TEST_TAGS)" ./...
	go test -timeout $(TEST_TIMEOUT) -p $(PG_TEST_PARALLEL) -tags "$(BUILD_TAGS)" $(PG_SHIPPED_ONLY_PKGS)

# Fail if the set of packages whose test binary changes when the pgvector tag is
# dropped no longer matches PG_SHIPPED_ONLY_PKGS. This is the assumption
# test-pg-both rests on, so it is checked rather than trusted: a new
# pgvector-gated file, or a new import of a package that has one, would
# otherwise silently stop being covered in the shipped-build configuration.
#
# Two steps, because a package's own source list is not enough. The first finds
# the packages the tag changes directly. The second walks the test dependency
# graph and adds every package that links one of them, since its test binary
# differs even though its own files do not.
pg-shipped-only-check:
	@set -e; \
	module="$$(go list -m)"; \
	tmp="$$(mktemp -d)"; \
	trap 'rm -rf "$$tmp"' EXIT; \
	fmt='{{.ImportPath}}|{{.GoFiles}}|{{.TestGoFiles}}|{{.XTestGoFiles}}|{{.CgoFiles}}'; \
	go list -deps -test -tags "$(BUILD_TAGS)" -f "$$fmt" ./... | sort > "$$tmp/shipped"; \
	go list -deps -test -tags "$(PG_TEST_TAGS)" -f "$$fmt" ./... | sort > "$$tmp/pgvector"; \
	diff "$$tmp/shipped" "$$tmp/pgvector" \
		| sed -n 's/^[<>] \([^|]*\)|.*/\1/p' \
		| sed 's/ \[.*//; s/\.test$$//' \
		| sort -u > "$$tmp/sensitive"; \
	go list -test -tags "$(BUILD_TAGS)" -f '{{.ImportPath}}|{{join .Deps " "}}' ./... > "$$tmp/deps"; \
	awk -v mod="$$module" -F'|' 'NR==FNR { sensitive[$$0]=1; next } { \
		name = $$1; \
		sub(/ \[.*/, "", name); sub(/\.test$$/, "", name); sub(/_test$$/, "", name); \
		if (index(name, mod) != 1) next; \
		hit = (name in sensitive); \
		if (!hit) { n = split($$2, d, " "); for (i = 1; i <= n && !hit; i++) if (d[i] in sensitive) hit = 1 } \
		if (hit) print name \
	}' "$$tmp/sensitive" "$$tmp/deps" \
		| sed "s|^$$module/|./|; s|^$$module$$|.|" \
		| sort -u > "$$tmp/actual"; \
	printf '%s\n' $(PG_SHIPPED_ONLY_PKGS) | sort -u > "$$tmp/expected"; \
	if ! diff -u "$$tmp/expected" "$$tmp/actual"; then \
		echo "PG_SHIPPED_ONLY_PKGS is stale ('-' expected, '+' actual). Update it in the Makefile; test-pg-both's coverage argument depends on it." >&2; \
		exit 1; \
	fi

require-test-db:
	@if [ -z "$$MSGVAULT_TEST_DB" ]; then \
		echo "MSGVAULT_TEST_DB must be set, e.g., postgres://user:pass@localhost:5432/db" >&2; \
		exit 1; \
	fi

# Network-check or update the vendored IANA vCard Elements registry. These are
# manual targets; CI validates handling coverage against the vendored snapshot.
vcard-registry-check:
	go run ./internal/vcard/cmd/update-registry

vcard-registry-update:
	go run ./internal/vcard/cmd/update-registry --write

# Regenerate the committed OpenAPI schemas and generated Go client.
# api/openapi.yaml is the published OpenAPI 3.1 schema; pkg/client/openapi.yaml
# is the OpenAPI 3.0 schema used by the Go client generator.
# The tools module pins the generator and its checksums independently of the
# client runtime, so generation does not resolve an unchecked dependency graph.
api-generate:
	@mkdir -p api pkg/client/generated
	set -e; tmp="$$(mktemp)"; trap 'rm -f "$$tmp"' EXIT; go run ./cmd/msgvault openapi > "$$tmp"; if [ -f api/openapi.yaml ] && cmp -s "$$tmp" api/openapi.yaml; then rm "$$tmp"; else mv "$$tmp" api/openapi.yaml; fi; trap - EXIT
	set -e; tmp="$$(mktemp)"; trap 'rm -f "$$tmp"' EXIT; go run ./cmd/msgvault openapi --version 3.0 --format yaml > "$$tmp"; if [ -f pkg/client/openapi.yaml ] && cmp -s "$$tmp" pkg/client/openapi.yaml; then rm "$$tmp"; else mv "$$tmp" pkg/client/openapi.yaml; fi; trap - EXIT
	cd pkg/client/generated && find . -maxdepth 1 -type f -name '*.go' ! -name 'generate.go' -delete && go tool -modfile=../../../tools/oapi-codegen/go.mod oapi-codegen -config config.yaml ../openapi.yaml
	go run ./internal/codegenfix/cmd pkg/client/generated/types.go pkg/client/generated/client.go

openapi-check: api-generate
	@git diff --exit-code -- $(OPENAPI_ARTIFACTS) || (echo "OpenAPI generated assets are stale; run 'make api-generate' and commit the changes." >&2; exit 1)
	@if [ -n "$$(git status --porcelain --untracked-files=all -- $(OPENAPI_ARTIFACTS))" ]; then \
		git status --short --untracked-files=all -- $(OPENAPI_ARTIFACTS); \
		echo "OpenAPI generated assets are stale; run 'make api-generate' and commit the changes." >&2; \
		exit 1; \
	fi

api-check: openapi-check

openapi: api-generate

# Install, generate, validate, test, and build the browser application. Web
# generation is intentionally separate from the Go-only OpenAPI targets so
# API client checks remain runnable on systems without Bun.
web-install: $(WEB_INSTALL_STAMP)

$(WEB_INSTALL_STAMP): web/package.json web/bun.lock $(wildcard web/patches/*.patch)
	cd web && $(DOWNLOAD_RETRY) bun install --frozen-lockfile
	@touch $(WEB_INSTALL_STAMP)

web-generate: web-install
	cd web && bun run generate

web-check: web-install
	cd web && bun run check:generated
	cd web && bun run check
	cd web && bun run check:kit-ui

web-test:
	cd web && bun run test $(WEB_TEST_ARGS)

# Use the remote browser server in CI, or install the locked Chromium locally.
# Keep other projects' cached browsers.
web-browser-install: web-install
	@if [ -z "$$PW_TEST_CONNECT_WS_ENDPOINT" ]; then \
		cd web && PLAYWRIGHT_SKIP_BROWSER_GC=1 bun node_modules/playwright/cli.js install chromium; \
	fi

# These specs do not start the repo-root daemon; Playwright builds the app.
web-test-browser: web-browser-install
	cd web && bun run test:browser $(WEB_BROWSER_TEST_ARGS)

# Browser gates use local Chromium or the remote Playwright server in CI.
# Build the real daemon and embedded UI before Playwright test timeouts start.
web-e2e: build web-browser-install
	cd web && bun run test:e2e

web-build: web-generate
	cd web && bun run build

# Replace prior generated output while preserving the compilation stub, copy
# Vite's complete production distribution into the Go embed tree, then validate
# the staged embed. Validation is a mandatory part of embedding: the tree is
# served without authentication, so every build that embeds it must reject
# hidden files, credential-pattern names, and untracked assets.
web-embed: web-build
	@mkdir -p internal/web/dist
	@find internal/web/dist -mindepth 1 -maxdepth 1 ! -name stub.html -exec rm -rf {} +
	@cp -R web/dist/. internal/web/dist/
	node scripts/check-web-assets.mjs

# Validate Vite's parsed release graph against the staged embed (runs as the
# final step of web-embed). The node test drives the same validator through
# missing, escaping, external, hidden/credential, and stale cases.
web-assets-check: web-embed
	node --test scripts/check-web-assets.test.mjs

smoke-web-release:
	node --test scripts/smoke-web-release.test.mjs
	bash scripts/smoke-web-release.sh

# Run against an already built or extracted executable; never install/rebuild it.
BINARY ?= ./msgvault
.PHONY: smoke-standalone
smoke-standalone:
	sh scripts/smoke-standalone.sh "$(BINARY)"

# Format code
fmt:
	go fmt ./...

# Prepare the linter in its own CI step.
lint-tools: custom-gcl

# Build golangci-lint with the plugins in .custom-gcl.yml into the
# repository-owned tool path. Strip repo-local Git variables so a build run
# from the commit hook does not inherit GIT_DIR. An existing binary is reused
# while it comes from fastgcl and is newer than .custom-gcl.yml and this file,
# which pin all versions.
custom-gcl:
	@if [ -x "$(CUSTOM_GCL_BIN)" ] && [ "$(CUSTOM_GCL_BIN)" -nt .custom-gcl.yml ] && [ "$(CUSTOM_GCL_BIN)" -nt Makefile ]; then case "$$("$(CUSTOM_GCL_BIN)" version --short 2>/dev/null)" in *-custom-gcl-fast-*) exit 0;; esac; fi; \
	mkdir -p "$(CI_TOOLS_BIN)"; \
	unset_args=$$(git rev-parse --local-env-vars 2>/dev/null | sed 's/^/-u /' | tr '\n' ' '); \
	env $$unset_args GOFLAGS=-buildvcs=false $(DOWNLOAD_RETRY) go run go.kenn.io/fastgcl@$(FASTGCL_VERSION) \
		-destination "$(CI_TOOLS_BIN)" -name custom-gcl

# Run linter (auto-fix)
lint: custom-gcl
	@mkdir -p "$(GOLANGCI_LINT_TMP)"
	TMPDIR="$(GOLANGCI_LINT_TMP)" "$(CUSTOM_GCL_BIN)" run --fix ./...

# Check the shared Huma API contract.
huma-check:
	@go run go.kenn.io/kit/cmd/huma-check@$(HUMA_CHECK_VERSION) -h >/dev/null 2>&1 || :; \
	go run go.kenn.io/kit/cmd/huma-check@$(HUMA_CHECK_VERSION) ./...

.PHONY: huma-check

# Run linter (CI, no auto-fix). The second pass lints the files that only the
# PostgreSQL-only CGO_ENABLED=0 build compiles. It covers the packages whose
# tests also build without CGO; the others' tests need the SQLite driver.
lint-ci: lint-ci-golangci

lint-ci-golangci: custom-gcl lint-workflow-retries install-scripts-check
	@mkdir -p "$(GOLANGCI_LINT_TMP)"
	TMPDIR="$(GOLANGCI_LINT_TMP)" "$(CUSTOM_GCL_BIN)" run ./...
	CGO_ENABLED=0 TMPDIR="$(GOLANGCI_LINT_TMP)" "$(CUSTOM_GCL_BIN)" run $(NOCGO_LINT_PKGS)
	@if [ -n "$$GITHUB_PATH" ]; then \
		$(MAKE) --no-print-directory vuln-tools; \
		printf '%s\n' "$(CI_TOOLS_BIN)" >> "$$GITHUB_PATH"; \
	fi

# Install and run the scanner from a repository-owned path so a stale tool
# installed by the base branch's pull-request workflow cannot replace it.
vuln-tools:
	@mkdir -p "$(CI_TOOLS_BIN)"
	GOBIN="$(CI_TOOLS_BIN)" $(DOWNLOAD_RETRY) go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)

vulncheck: vuln-tools
	"$(GOVULNCHECK_BIN)" -tags "$(BUILD_TAGS)" ./...

# Install pre-commit and pre-push hooks via prek
install-hooks:
	@if ! command -v prek >/dev/null 2>&1; then \
		echo "prek not found. Install with: brew install prek" >&2; \
		exit 1; \
	fi
	@HOOKS_PATH=$$(git config --get core.hooksPath 2>/dev/null); \
	if [ "$$HOOKS_PATH" = ".githooks" ]; then \
		git config --unset core.hooksPath; \
	elif [ -n "$$HOOKS_PATH" ]; then \
		echo "core.hooksPath is set to '$$HOOKS_PATH' — unset it first if intended" >&2; \
		exit 1; \
	fi
	prek install

# Tidy dependencies
tidy:
	go mod tidy

# Run benchmarks (query engine smoke test)
bench:
	go test -tags "$(BUILD_TAGS)" -run=^$$ -bench=. -benchtime=1s -count=1 ./internal/query/ ./internal/query/analytics

# Install docs dependencies
docs-install:
	cd docs && uv sync --frozen

# Build docs site
docs-build:
	cd docs && bash ./vercel-build.sh

# Serve the complete site locally with the same layout used by deployment.
docs-serve: docs-build
	cd docs && uv run --frozen python -m http.server 8000 --bind 127.0.0.1 --directory site

# Fold changelog fragments into a release
.PHONY: changelog-release
changelog-release:
	python3 docs/scripts/changelog.py release "$(RELEASE_VERSION)" "$(RELEASE_DATE)"

# Check docs sources and build output
docs-check:
	bash scripts/check-docs.sh

# Run the deterministic fixture selector and review-report unit tests.
docs-fixture-test:
	python3 -m unittest docs/fixtures/test_select_enron_fixture.py

# Validate the pinned, manually reviewed docs-fixtures branch in a disposable
# directory. The explicit offline mode is a local opt-in and prints SKIP.
docs-fixture-check:
	@fixture_tmp="$$(mktemp -d /tmp/msgvault-docs-fixture-check.XXXXXX)"; \
	trap 'rm -rf "$$fixture_tmp"' EXIT; \
	bash docs/fixtures/hydrate-fixture.sh --output-dir "$$fixture_tmp"

# Exercise the real importer, cache, daemon, and relationship API against the
# hydrated fixture. This is deliberately outside make test.
docs-fixture-smoke:
	@fixture_tmp="$$(mktemp -d /tmp/msgvault-docs-fixture-smoke.XXXXXX)"; \
	trap 'rm -rf "$$fixture_tmp"' EXIT; \
	bash docs/fixtures/hydrate-fixture.sh --output-dir "$$fixture_tmp/fixture"; \
	bash docs/fixtures/run-smoke.sh "$$fixture_tmp/fixture"

# Generate docs screenshots from the isolated real-daemon fixture pipeline.
docs-web-screenshots:
	bash docs/screenshots/generate-web-fixture-screenshots.sh

# Regenerate docs screenshots. With DOCS_SCREENSHOTS_OUTPUT set, build the
# complete docs-generated-assets tree into $(DOCS_SCREENSHOTS_OUTPUT)/assets
# using only Docker on the host.
docs-screenshots:
ifdef DOCS_SCREENSHOTS_OUTPUT
	bash docs/screenshots/build-generated-assets.sh "$(DOCS_SCREENSHOTS_OUTPUT)"
else
	bash docs/screenshots/generate-all.sh
endif

# Publish curated static docs assets to local asset branch
docs-assets-branch:
	bash docs/assets/update-static-assets-branch.sh

# Publish generated docs assets to local asset branch
docs-generated-assets-branch:
	bash docs/screenshots/update-generated-assets-branch.sh

# Build the MIME shootout tool
shootout:
	CGO_ENABLED=1 go build -o mimeshootout ./scripts/mimeshootout

# Run MIME shootout
run-shootout: shootout
	./mimeshootout -limit 1000

# Show help
help:
	@echo "msgvault build targets:"
	@echo ""
	@echo "  build          - Debug build"
	@echo "  build-release  - Release build (optimized, stripped)"
	@echo "  homebrew       - Homebrew formula build into BINDIR (DISTRIBUTION=homebrew, system libduckdb)"
	@echo "  install        - Install to ~/.local/bin or GOPATH"
	@echo ""
	@echo "  test           - Run SQLite tests with automatic CPU/memory scaling (TEST_PROFILE=standard disables)"
	@echo "  test-v         - Run tests (verbose)"
	@echo "  test-cli-e2e    - Build and test the CLI on a synthetic archive"
	@echo "  test-shards    - Run SHARDED_TEST_PKGS as TEST_SHARDS concurrent processes each"
	@echo "  test-unsharded - Run every package except SHARDED_TEST_PKGS (CI's test lane)"
	@echo "  test-pg-packages - Run PostgreSQL tests for PKGS"
	@echo "  fmt            - Format code"
	@echo "  lint           - Run linter (auto-fix)"
	@echo "  lint-ci        - Run linter (CI, no auto-fix)"
	@echo "  vulncheck      - Run the pinned Go vulnerability scanner"
	@echo "  tidy           - Tidy go.mod"
	@echo "  vcard-registry-check - Network-check IANA registry drift (manual; not CI)"
	@echo "  vcard-registry-update - Update the vendored IANA vCard registry"
	@echo "  openapi        - Regenerate OpenAPI specs and generated Go client"
	@echo "  openapi-check  - Check committed OpenAPI specs and generated Go client are up to date"
	@echo "  api-check      - Alias for openapi-check"
	@echo "  web-install    - Install pinned browser application dependencies"
	@echo "  web-generate   - Regenerate browser API types from the OpenAPI schema"
	@echo "  web-check      - Check browser types and generated API artifacts"
	@echo "  web-test       - Run browser application unit tests"
	@echo "  web-test-browser - Run browser and virtualizer Playwright tests"
	@echo "  web-build      - Build the browser application"
	@echo "  web-embed      - Build, stage, and validate browser assets for Go embedding"
	@echo "  web-assets-check - Validate the release asset graph and run the validator's tests"
	@echo "  smoke-web-release - Build and exercise an isolated release-style daemon"
	@echo "  smoke-standalone - Check a built/downloaded executable (BINARY=./msgvault)"
	@echo "  install-hooks  - Install pre-commit and pre-push hooks via prek"
	@echo "  clean          - Remove build artifacts and worktree-local dependencies"
	@echo ""
	@echo "  docs-install   - Install docs dependencies"
	@echo "  docs-build     - Build docs site"
	@echo "  docs-serve     - Build and serve the complete site locally"
	@echo "  docs-check     - Run docs validation"
	@echo "  docs-screenshots - Regenerate docs screenshots"
	@echo "  docs-assets-branch - Publish static docs assets branch"
	@echo "  docs-generated-assets-branch - Publish generated docs assets branch"
	@echo ""
	@echo "  bench          - Run query engine benchmarks"
	@echo "  shootout       - Build MIME shootout tool"
	@echo "  run-shootout   - Run MIME shootout"

.PHONY: lint-workflow-retries
lint-workflow-retries:
	GOOS= GOARCH= go run go.kenn.io/kit/cmd/kennlint@v0.47.3 workflow-retries

# Workflow actions run at the commits in .github/workflows/actions.lock,
# including actions that other actions call. The organization requires
# SHA-pinned actions, and the lockfile is what satisfies that for nested refs.
# The $/ composite actions in .github/actions use the same lockfile for
# their nested actions, so their refs must match its dependency keys.
# The version comes from constraints.ghActionsLock in renovate.json.
# Renovate uses the same version when it regenerates the lockfile after
# bumping an action.
GH_ACTIONS_LOCK_VERSION ?= $(shell sed -nE "s/^[[:space:]]*\"?ghActionsLock\"?:[[:space:]]*[\"']([^\"']*)[\"'].*/\1/p" renovate.json)

.PHONY: gh-actions-lock-install actions-lock actions-lock-check-local actions-lock-check

gh-actions-lock-install:
	@test -n "$(GH_ACTIONS_LOCK_VERSION)" || { echo "constraints.ghActionsLock is missing from renovate.json" >&2; exit 1; }
	@if [ "$$(gh actions-lock --version 2>/dev/null)" != "actions-lock version $(GH_ACTIONS_LOCK_VERSION)" ]; then \
		gh extension remove actions-lock >/dev/null 2>&1 || true; \
		gh extension install github/gh-actions-lock --pin $(GH_ACTIONS_LOCK_VERSION); \
	fi

# Lock every workflow action after adding or bumping a `uses:` line
actions-lock: gh-actions-lock-install
	gh actions-lock --no-interactive

# Offline check that every workflow action has a lockfile entry
actions-lock-check-local: gh-actions-lock-install
	gh actions-lock --verify-local

# Network check that the lockfile is complete and every locked commit is still valid
actions-lock-check: gh-actions-lock-install
	gh actions-lock --verify

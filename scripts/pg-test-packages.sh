#!/usr/bin/env bash
# Find packages whose tests can read MSGVAULT_TEST_DB: their test program
# links a helper that reads it, or one of their own test files names it. No
# other package's tests can tell PostgreSQL from SQLite, so running them in a
# PostgreSQL lane only repeats the SQLite suite.
#
# Usage: scripts/pg-test-packages.sh <tags> [prefix]
# A prefix such as internal/store/ keeps only the packages below it.
set -euo pipefail

tags=${1:?build tags}
prefix=${2:-}
helpers=' go\.kenn\.io/msgvault/internal/testutil(/dbtest)? '

{
	go list -test -tags "$tags" -f '{{.ImportPath}} {{join .Deps " "}} ' ./... |
		grep -E "^[^ ]+\.test .*$helpers" | cut -d ' ' -f 1 | sed 's/\.test$//'
	git grep -l MSGVAULT_TEST_DB -- '*_test.go' | xargs dirname | sort -u | sed 's|^|./|' |
		xargs go list -tags "$tags"
	# Keep the sweep lock-order test in the PostgreSQL lane after its move
	# out of store. It exercises the lock planner without opening a database.
	go list -tags "$tags" ./internal/store/sweep/ledger
} | sort -u | grep "^go\.kenn\.io/msgvault/$prefix"

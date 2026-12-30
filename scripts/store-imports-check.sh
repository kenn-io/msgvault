#!/usr/bin/env bash
# Fail if internal/store links a storage package that was split out of it.
# The split saves rebuilds only while Store does not depend on the package.
#
# A split package exports a New constructor or takes dbcore.Core to open its own
# transactions. The packages below internal/store that Store does use hold shared
# SQL, records and locks, and do neither.
#
# Usage: scripts/store-imports-check.sh <tags>
set -euo pipefail

tags=${1:?build tags}
files=$(go list -deps -tags "$tags" -f '{{$p := .}}{{range .GoFiles}}{{$p.ImportPath}} {{$p.Dir}}/{{.}}
{{end}}' ./internal/store | grep '^go\.kenn\.io/msgvault/internal/store/')

bad=$(while read -r package file; do
	if grep -qE '^func New|dbcore\.Core\b' "$file"; then echo "$package"; fi
done <<<"$files" | sort -u)
if [ -n "$bad" ]; then
	echo "internal/store must not import these packages, directly or through another package:" >&2
	echo "$bad" >&2
	echo "Move what Store needs into a package that has no constructor and does not use dbcore.Core, such as internal/store/sweep/ledger." >&2
	exit 1
fi

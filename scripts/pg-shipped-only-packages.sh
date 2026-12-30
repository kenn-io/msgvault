#!/usr/bin/env bash
# List the packages whose test binary changes when the pgvector tag is dropped.
# test-pg-both runs only these in the shipped build, because every other package
# compiles the same test binary in both.
#
# A package's own source list is not enough. The first step finds the packages
# the tag changes directly. The second walks the test dependency graph and adds
# every package that links one of them, since its test binary differs even
# though its own files do not.
#
# Usage: scripts/pg-shipped-only-packages.sh <shipped tags> <pgvector tags>
set -euo pipefail

shipped_tags=${1:?shipped build tags}
pgvector_tags=${2:?pgvector build tags}
module=$(go list -m)

fmt='{{.ImportPath}}|{{.GoFiles}}|{{.TestGoFiles}}|{{.XTestGoFiles}}|{{.CgoFiles}}'
shipped=$(go list -deps -test -tags "$shipped_tags" -f "$fmt" ./... | sort)
pgvector=$(go list -deps -test -tags "$pgvector_tags" -f "$fmt" ./... | sort)
deps=$(go list -test -tags "$shipped_tags" -f '{{.ImportPath}}|{{join .Deps " "}}' ./...)
sensitive=$({ diff <(echo "$shipped") <(echo "$pgvector") || true; } |
	sed -n 's/^[<>] \([^|]*\)|.*/\1/p' |
	sed 's/ \[.*//; s/\.test$//' |
	sort -u)

# The final grep fails on an empty list, which would skip the shipped build.
awk -v mod="$module" -F'|' 'NR==FNR { sensitive[$0]=1; next } {
	name = $1
	sub(/ \[.*/, "", name); sub(/\.test$/, "", name); sub(/_test$/, "", name)
	if (index(name, mod) != 1) next
	hit = (name in sensitive)
	if (!hit) { n = split($2, d, " "); for (i = 1; i <= n && !hit; i++) if (d[i] in sensitive) hit = 1 }
	if (hit) print name
}' <(echo "$sensitive") <(echo "$deps") |
	sed "s|^$module/|./|; s|^$module$|.|" |
	sort -u |
	grep .

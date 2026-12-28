#!/usr/bin/env bash
# Run one Go package's tests as several concurrent processes.
#
# A package's tests run one at a time inside a single test binary, so a package
# with thousands of tests sets the wall clock for the whole job no matter how
# many cores the runner has. This compiles the package once, lists its tests,
# deals them by recorded duration if the package has a weights file for the
# selected database, or round-robin otherwise. Each shard runs with -test.run
# pinned to its names and runs them in random order, printing the seed.
#
# Every shard's test2json events are collected in gotestsum/<suite>.json under
# the current directory, the file CI uploads as an artifact. The suite defaults
# to the package's last path element.
#
# Usage: scripts/test-package-shards.sh <package> [shards=4] [tags] [timeout=60m] [suite]
# TEST_SKIP, a -test.skip pattern, leaves out tests the caller runs elsewhere.
# TEST_PART=<index>/<count> runs one of several equal parts of the package, so
# that machines can split it. Every part starts <shards> processes.
# Mirrors scripts/test-package-shards.ps1, which the Windows lanes use.
set -euo pipefail

package=${1:?package (e.g. ./internal/store)}
shard_count=${2:-4}
tags=${3:-}
timeout=${4:-60m}
part=${TEST_PART:-1/1}
if ! [[ $part =~ ^([1-9][0-9]*)/([1-9][0-9]*)$ ]] || [ "${BASH_REMATCH[1]}" -gt "${BASH_REMATCH[2]}" ]; then
	echo "Invalid TEST_PART: $part" >&2
	exit 2
fi
part_index=${BASH_REMATCH[1]}
part_count=${BASH_REMATCH[2]}

package_info=$(go list ${tags:+-tags "$tags"} -f '{{.Dir}}{{"\t"}}{{.ImportPath}}' "$package")
IFS=$'\t' read -r package_dir import_path <<<"$package_info"
suite=${5:-${import_path##*/}}
json="$PWD/gotestsum/$suite.json"
script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
test_binary="$work/tests"

# gotestsum is a tool dependency of this module, which the package under test
# need not belong to. test2json turns each shard's -test.v=test2json output
# into the events go test -json prints; gotestsum records them and prints them
# as verbose test output.
(cd "$script_dir" && go build -o "$work/gotestsum" gotest.tools/gotestsum && go build -o "$work/test2json" cmd/test2json)

# Like go test without -c, leave out debugger data, which slows linking a lot.
# Stack traces do not need it.
go test -c -ldflags="-s -w" -o "$test_binary" ${tags:+-tags "$tags"} "$package"
if [ ! -x "$test_binary" ]; then
	# go test -c writes nothing for a package without test files.
	echo "No tests found in $package"
	exit 0
fi

# Listing runs the package's init and TestMain, so a failure there is a real
# failure, not an empty package. Kept out of a process substitution and read
# with a loop so both the exit status and macOS's Bash 3.2 are honored.
names_file="$work/names"
if ! "$test_binary" '-test.list=^(Test|Example|Fuzz)' >"$names_file"; then
	echo "Listing tests in $package failed" >&2
	exit 1
fi
test_names=()
while IFS= read -r name; do
	test_names+=("$name")
done <"$names_file"
if [ "${#test_names[@]}" -eq 0 ]; then
	echo "No tests found in $package"
	exit 0
fi

active_shards=$((shard_count * part_count))
if [ "${#test_names[@]}" -lt "$active_shards" ]; then
	active_shards=${#test_names[@]}
fi

# Deal tests to the shards of every part, then run only this part's shards.
own_shards=()
for ((i = part_index - 1; i < active_shards; i += part_count)); do
	own_shards+=("$i")
done
if [ "${#own_shards[@]}" -eq 0 ]; then
	echo "No tests for part $part of $package"
	exit 0
fi

echo "Running part $part of ${#test_names[@]} tests from $package in ${#own_shards[@]} shards"

for ((i = 0; i < active_shards; i++)); do
	: >"$work/shard-$i.names"
done
backend=sqlite
case "${MSGVAULT_TEST_DB:-}" in
	postgres://*|postgresql://*) backend=postgres ;;
esac
weights_file="$package_dir/testdata/shard-weights-$backend.txt"
if [ -f "$weights_file" ]; then
	# Keep current top-level tests only, ordered by duration for the median.
	LC_ALL=C awk 'NR == FNR { names[$0] = 1; next }
		/^--- (PASS|SKIP|FAIL): / && ($3 in names) {
			seconds = $4; gsub(/[()s]/, "", seconds); print seconds, $3
		}' "$names_file" "$weights_file" | LC_ALL=C sort -k1,1g >"$work/weights"
	LC_ALL=C awk 'FILENAME == ARGV[1] { weights[$2] = $1; ordered[++n] = $1; next }
		{
			median = n % 2 ? ordered[(n + 1) / 2] : (ordered[n / 2] + ordered[n / 2 + 1]) / 2
			print ($0 in weights ? weights[$0] : median), FNR, $0
		}' "$work/weights" "$names_file" | LC_ALL=C sort -k1,1gr -k2,2n |
		LC_ALL=C awk -v shards="$active_shards" -v prefix="$work/shard-" '{
			lightest = 0
			for (i = 1; i < shards; i++) if (total[i] < total[lightest]) lightest = i
			print $3 >> (prefix lightest ".names")
			total[lightest] += $1 + 0.01
		}'
else
	for ((i = 0; i < ${#test_names[@]}; i++)); do
		printf '%s\n' "${test_names[$i]}" >>"$work/shard-$((i % active_shards)).names"
	done
fi

pids=()
for i in "${own_shards[@]}"; do
	# Test names are Go identifiers: no regex metacharacters to escape.
	pattern="^($(paste -sd '|' "$work/shard-$i.names"))$"
	# The time keyword reports the shard's wall clock for its package line
	# without needing a sub-second clock that macOS's Bash 3.2 lacks.
	(
		cd "$package_dir"
		TIMEFORMAT=%3R
		{ time "$work/gotestsum" --format standard-verbose --format-icons text --jsonfile "$work/shard-$i.json" \
			--raw-command -- "$work/test2json" -t -p "$import_path" \
			"$test_binary" -test.v=test2json -test.shuffle=on "-test.run=$pattern" ${TEST_SKIP:+"-test.skip=$TEST_SKIP"} "-test.timeout=$timeout" >"$work/shard-$i.out" 2>&1; } 2>"$work/shard-$i.time"
	) &
	pids[i]=$!
done

# Each shard's results end with the package line go test prints, so a reader
# of the log can tell which package the named results above it belong to.
elapsed() {
	local seconds
	seconds=$(tail -n 1 "$work/shard-$1.time" 2>/dev/null) || true
	printf '%ss' "${seconds:-0.000}"
}

mkdir -p "${json%/*}"
: >"$json"
failed=0
for i in "${own_shards[@]}"; do
	count=$(( $(wc -l <"$work/shard-$i.names") ))
	status=0
	wait "${pids[$i]}" || status=$?
	if [ -f "$work/shard-$i.json" ]; then
		cat "$work/shard-$i.json" >>"$json"
	fi
	if [ "$status" -eq 0 ]; then
		awk '/^-test\.shuffle |^[[:space:]]*--- (PASS|SKIP): /' "$work/shard-$i.out"
		printf 'ok  \t%s\t%s\n' "$import_path" "$(elapsed "$i")"
		seconds=$(LC_ALL=C awk '/^--- (PASS|SKIP|FAIL): / { seconds += substr($4, 2) } END { print seconds + 0 }' "$work/shard-$i.out")
		echo "ok shard $((i + 1)): $count tests, ${seconds}s"
	else
		failed=1
		echo "shard $((i + 1)) failed" >&2
		cat "$work/shard-$i.out"
		echo "-test.run=^($(paste -sd '|' "$work/shard-$i.names"))$"
		printf 'FAIL\t%s\t%s\n' "$import_path" "$(elapsed "$i")"
	fi
done

exit $failed

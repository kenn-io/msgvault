#!/usr/bin/env bash
# Check the message msgvault.exe prints on a CPU it does not support. Run it on
# Windows with `mise run test-unsupported-cpu`, which provides Intel SDE.
set -euo pipefail

archive="$(cygpath -u "$(mise where http:intel-sde)")/sde.tar.xz"
out="$(mktemp -d)"
trap 'rm -rf "$out"' EXIT
/c/msys64/usr/bin/xz.exe -dc "$archive" | tar -xf - -C "$out" --strip-components=1
check() {
  chip="$1"
  want="$2"
  code=0
  "$out/sde.exe" "-$chip" -- ./msgvault.exe --help > "$out/$chip.out" 2> "$out/$chip.err" || code=$?
  got="$(tr -d '\r' < "$out/$chip.err")"
  if [ "$code" -ne 1 ] || [ "$got" != "$want" ]; then
    echo "::error::sde -$chip: exit $code, stderr: $got"
    cat "$out/$chip.out"
    exit 1
  fi
  echo "sde -$chip: $got"
}
check pnr "msgvault: this CPU is not supported. Missing: AVX, AVX2, FMA, BMI1, BMI2, LZCNT, MOVBE."
check snb "msgvault: this CPU is not supported. Missing: AVX2, FMA, BMI1, BMI2, LZCNT, MOVBE."

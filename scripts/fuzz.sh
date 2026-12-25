#!/usr/bin/env bash
# Run every native Go fuzz target in hv, one after another, for a fixed time
# each (issue #73).
#
#   scripts/fuzz.sh                       every target, 30s each
#   scripts/fuzz.sh 2m                    every target, 2 minutes each
#   scripts/fuzz.sh 20s ./internal/pane   only the targets in one package
#
# FUZZ_PARALLEL sets -parallel (default: Go's, one worker per CPU).
# FUZZ_SHARD=i/n runs only every n-th target starting at the i-th (1-based), in
# a fixed order, so CI can split the targets across n parallel jobs and a new
# target lands in some shard without anyone editing the workflow.
#
# Targets are found with `go test -list` in every package that has a
# `func Fuzz` in a test file, so a new FuzzXxx is picked up without editing
# this script. A target that fails leaves its input under
# <package>/testdata/fuzz/FuzzXxx/; commit that file with the fix, and it
# replays as a seed on every plain `go test` from then on. The script keeps
# going after a failure so one run reports every failing target, and exits
# non-zero if any failed.
set -uo pipefail

fuzztime="${1:-30s}"
shift || true
pkgs=("$@")
if [ ${#pkgs[@]} -eq 0 ]; then
  pkgs=(./...)
fi
parallel=()
if [ -n "${FUZZ_PARALLEL:-}" ]; then
  parallel=(-parallel "$FUZZ_PARALLEL")
fi
shard=0
shards=1
if [ -n "${FUZZ_SHARD:-}" ]; then
  shard=$((${FUZZ_SHARD%/*} - 1))
  shards=${FUZZ_SHARD#*/}
fi

# Only packages with a fuzz target are listed: `go test -list` builds a test
# binary, and building one for every package would cost CI minutes for nothing.
fuzzpkgs=()
while IFS=$'\t' read -r pkg dir; do
  if grep -lqs '^func Fuzz' "$dir"/*_test.go; then
    fuzzpkgs+=("$pkg")
  fi
done < <(go list -f '{{.ImportPath}}{{"\t"}}{{.Dir}}' "${pkgs[@]}")

failed=()
ran=0
idx=0
for pkg in "${fuzzpkgs[@]}"; do
  targets=$(go test -list '^Fuzz' "$pkg" | grep '^Fuzz' || true)
  for t in $targets; do
    mine=$((idx % shards == shard))
    idx=$((idx + 1))
    [ "$mine" -eq 1 ] || continue
    ran=$((ran + 1))
    echo "::group::$pkg $t ($fuzztime)"
    if ! go test -run '^$' -fuzz "^${t}\$" -fuzztime "$fuzztime" "${parallel[@]}" "$pkg"; then
      failed+=("$pkg $t")
    fi
    echo "::endgroup::"
  done
done

echo "ran $ran of $idx fuzz targets for $fuzztime each"
if [ ${#failed[@]} -gt 0 ]; then
  echo "failing targets:"
  printf '  %s\n' "${failed[@]}"
  exit 1
fi
if [ "$ran" -eq 0 ]; then
  echo "no fuzz targets found"
  exit 1
fi

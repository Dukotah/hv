#!/usr/bin/env bash
# bench-compare.sh compares hv's benchmarks between two commits on this machine
# and fails on a clear regression. CI's bench job (.github/workflows/bench.yml)
# runs exactly this; run it locally the same way:
#
#   scripts/bench-compare.sh origin/main          # base ref; head is the work tree
#
# How it keeps a noisy machine from deciding the answer:
#
#   - Both sides are compiled first (go test -c), then run INTERLEAVED, one
#     round of base and one of head at a time, alternating which goes first. A
#     slow minute on a shared runner lands on both sides instead of one.
#   - Each benchmark gets BENCH_COUNT samples per side (default 8), and
#     benchstat compares medians with a Mann-Whitney U test.
#   - scripts/benchgate fails only past a threshold AND p < 0.05 (see its doc),
#     and then the regressed benchmarks are measured again, from scratch; only
#     a regression seen in both passes fails.
#
# Environment:
#   BENCH_COUNT  samples per side (default 8)
#   BENCH_TIME   -benchtime per sample (default 200ms)
#   BENCH_PKGS   packages with benchmarks (default: the list below)
#   BENCH_OUT    directory for the raw results and reports (default: a temp dir)
#   BENCH_THRESHOLD  percent, passed to benchgate (default 20)
#
# Needs benchstat on PATH: go install golang.org/x/perf/cmd/benchstat@latest
set -euo pipefail

base_ref=${1:?usage: scripts/bench-compare.sh <base-ref>}
count=${BENCH_COUNT:-8}
benchtime=${BENCH_TIME:-200ms}
threshold=${BENCH_THRESHOLD:-20}
pkgs=${BENCH_PKGS:-"./internal/pane ./internal/ui ./internal/session ./internal/daemon ./internal/remote ./internal/layout ./internal/rank ./internal/input"}

root=$(git rev-parse --show-toplevel)
out=${BENCH_OUT:-$(mktemp -d)}
mkdir -p "$out"
work=$(mktemp -d)
cleanup() {
	git -C "$root" worktree remove --force "$work/base" >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT

command -v benchstat >/dev/null || { echo "benchstat not found: go install golang.org/x/perf/cmd/benchstat@latest" >&2; exit 2; }

git -C "$root" worktree add --quiet --detach "$work/base" "$base_ref"
declare -A tree=([base]="$work/base" [head]="$root")

# compile builds one test binary per package per side. A package with no
# benchmarks on a side (the base of the PR that adds them) is skipped there.
compile() {
	local side=$1 pkg name
	mkdir -p "$work/bin/$side"
	for pkg in $pkgs; do
		name=$(basename "$pkg")
		if [ -d "${tree[$side]}/$pkg" ]; then
			(cd "${tree[$side]}" && go test -c -o "$work/bin/$side/$name.test" "$pkg") ||
				echo "bench-compare: $side: $pkg does not build; skipped" >&2
		fi
	done
}

# round runs every binary of one side once, from its package directory so that
# testdata resolves, appending to $out/<file>.
round() {
	local side=$1 pattern=$2 file=$3 pkg name bin
	for pkg in $pkgs; do
		name=$(basename "$pkg")
		bin="$work/bin/$side/$name.test"
		[ -x "$bin" ] || continue
		(cd "${tree[$side]}/$pkg" && "$bin" -test.run '^$' -test.bench "$pattern" -test.benchmem \
			-test.count 1 -test.benchtime "$benchtime") >>"$out/$file" 2>>"$out/$file.err" ||
			echo "bench-compare: $side $pkg failed; see $out/$file.err" >&2
	done
}

# measure takes $count interleaved samples per side.
measure() {
	local pattern=$1 tag=$2 i
	: >"$out/base$tag.txt"
	: >"$out/head$tag.txt"
	for ((i = 1; i <= count; i++)); do
		if ((i % 2)); then
			round base "$pattern" "base$tag.txt"
			round head "$pattern" "head$tag.txt"
		else
			round head "$pattern" "head$tag.txt"
			round base "$pattern" "base$tag.txt"
		fi
		echo "bench-compare: round $i/$count done" >&2
	done
}

compile base
compile head

measure . ""
(cd "$out" && benchstat base.txt head.txt) >"$out/benchstat.txt" 2>/dev/null
(cd "$out" && benchstat -format csv base.txt head.txt) >"$out/benchstat.csv" 2>/dev/null
cat "$out/benchstat.txt"

gate() { (cd "$root" && go run ./scripts/benchgate -threshold "$threshold" "$@"); }

status=0
gate -names "$out/regressed.txt" -pattern "$out/rerun.txt" <"$out/benchstat.csv" | tee "$out/gate.txt" || status=$?
if [ "$status" -eq 1 ]; then
	echo "bench-compare: confirming the regressions with a second, independent pass" >&2
	measure "$(cat "$out/rerun.txt")" "-confirm"
	(cd "$out" && benchstat -format csv base-confirm.txt head-confirm.txt) >"$out/benchstat-confirm.csv" 2>/dev/null
	(cd "$out" && benchstat base-confirm.txt head-confirm.txt) >"$out/benchstat-confirm.txt" 2>/dev/null
	status=0
	gate -only "$out/regressed.txt" <"$out/benchstat-confirm.csv" | tee "$out/gate-confirm.txt" || status=$?
fi
echo "bench-compare: results in $out" >&2
exit "$status"

#!/usr/bin/env bash
# Compares the performance of two checkouts of Roomette on this host. It
# builds examples/bench in each, and runs its workloads and the Go
# benchmarks of each in turns, base first in odd rounds and head first in
# even ones, so that both see the same machine; benchstat then compares
# them.
#
#	tools/ci/bench.sh BASE HEAD OUT [PROGRAMS]
#
# BASE and HEAD are the checkouts' directories. OUT receives base-guest.txt
# and head-guest.txt, the workloads' times as Go benchmark results;
# base-micro.txt and head-micro.txt, the Go benchmarks'; guest.txt and
# micro.txt, what benchstat made of them; summary.md; and raw/, what every
# run printed. PROGRAMS is a directory from tools/ci/programs.sh: with it,
# the workloads also run in x86-64 guests and the simd programs run.
#
# ROUNDS (6) is how many times each side runs. The script fails if head
# does not build, or a run of head's workloads or Go benchmarks fails.
set -uo pipefail

if [ $# -lt 3 ]; then
	echo "usage: $0 BASE HEAD OUT [PROGRAMS]" >&2
	exit 2
fi
base=$(cd "$1" && pwd) && head=$(cd "$2" && pwd) && mkdir -p "$3/raw" && out=$(cd "$3" && pwd) || exit 2
programs=""
if [ -n "${4:-}" ]; then
	programs=$(cd "$4" && pwd) || exit 2
fi
rounds=${ROUNDS:-6}
exe=$(go env GOEXE)
# BENCHSTAT is the benchstat command: benchstat if there is one, or the
# pinned release through go run.
benchstat=${BENCHSTAT:-}
if [ -z "$benchstat" ]; then
	if command -v benchstat > /dev/null; then
		benchstat=benchstat
	else
		benchstat="go run golang.org/x/perf/cmd/benchstat@v0.0.0-20261117185222-4febdb082b2c"
	fi
fi
packages="./internal/kernel ./internal/x64 ./internal/a64 ./zdisk ./virtiofs"
status=0

# native is a path as the programs that bash starts take it: on Windows,
# C:/... rather than Git Bash's /c/....
native() {
	if command -v cygpath > /dev/null; then cygpath -m "$1"; else echo "$1"; fi
}

dir() { if [ "$1" = base ]; then echo "$base"; else echo "$head"; fi; }

(cd "$head" && go build -o "$out/ci$exe" ./tools/ci) || exit 1
for side in base head; do
	if ! (cd "$(dir $side)" && go build -o "$out/$side-bench$exe" ./examples/bench); then
		echo "::error::examples/bench of $side does not build"
		exit 1
	fi
	: > "$out/$side-guest.txt"
	: > "$out/$side-micro.txt"
done

# workload SIDE ROUND NAME COMMAND...: runs one of examples/bench's
# commands and adds its times, named NAME/workload, to SIDE's results.
workload() {
	local side=$1 round=$2 name=$3 raw="$out/raw/$1-$2-$3.txt"
	shift 3
	if ! "$@" > "$raw" 2>&1; then
		echo "::warning::$side failed to run the $name workloads in round $round"
		tail -n 20 "$raw"
		if [ "$side" = head ]; then status=1; fi
	fi
	if ! "$out/ci$exe" bench -prefix "$name" < "$raw" >> "$out/$side-guest.txt"; then
		if [ "$side" = head ]; then status=1; fi
	fi
}

guest() {
	local side=$1 round=$2 bench="$out/$1-bench$exe"
	workload "$side" "$round" arm64 "$bench" cpu switch mem disk net rng
	workload "$side" "$round" smp4 "$bench" -cpus 4 smp pods
	# A chunk of per-CPU memory holds a unit for every CPU, so pods take
	# the largest chunks on a guest with the most CPUs.
	workload "$side" "$round" smp16 "$bench" -cpus 16 pods
	if [ -n "$programs" ]; then
		workload "$side" "$round" amd64 "$bench" -busybox "$(native "$programs/busybox-amd64")" cpu switch
		# x86-64-v4 on every host, so that the v4 programs run where the
		# processor has no AVX-512 too.
		# The old variable is for a base from before ROOMETTE_DEBUG.
		workload "$side" "$round" simd env ROOMETTE_X64_LEVEL=v4 ROOMETTE_DEBUG=x64level=v4 "$bench" -simd "$(native "$programs")" simd
	fi
}

micro() {
	local side=$1 round=$2 raw="$out/raw/$1-$2-micro.txt"
	# One package at a time (-p 1), so that no benchmark shares the host.
	# shellcheck disable=SC2086
	if ! (cd "$(dir "$side")" && go test -p 1 -run '^$' -bench . -count 1 -timeout 30m $packages) > "$raw" 2>&1; then
		echo "::warning::the Go benchmarks of $side failed in round $round"
		grep -E -A 5 '^(--- FAIL|panic:|FAIL)' "$raw" | head -n 40
		if [ "$side" = head ]; then status=1; fi
	fi
	grep -E '^(Benchmark|goos:|goarch:|pkg:|cpu:)' "$raw" >> "$out/$side-micro.txt"
}

for round in $(seq 1 "$rounds"); do
	if [ $((round % 2)) = 1 ]; then order="base head"; else order="head base"; fi
	for side in $order; do guest "$side" "$round"; done
	for side in $order; do micro "$side" "$round"; done
	echo "round $round of $rounds done"
done

# A workload that base ran and head never did: head failed it every time,
# or no longer has it.
lost=$(comm -23 <(grep -o '^Benchmark[^ ]*' "$out/base-guest.txt" | sort -u) <(grep -o '^Benchmark[^ ]*' "$out/head-guest.txt" | sort -u))
if [ -n "$lost" ]; then
	echo "::warning::head has no results for workloads that base ran:" $lost
fi

cd "$out" || exit 1
for kind in guest micro; do
	# shellcheck disable=SC2086
	$benchstat base="base-$kind.txt" head="head-$kind.txt" > "$kind.txt" || status=1
done

{
	echo "## Performance: $("./ci$exe" host)"
	echo
	echo "Head \`$(git -C "$head" rev-parse --short HEAD)\` against base \`$(git -C "$base" rev-parse --short HEAD)\` on this runner: $rounds rounds, each of which runs both."
	echo
} > summary.md
"./ci$exe" changes -title "$(go env GOOS)/$(go env GOARCH)" -summary summary.md -annotate guest.txt micro.txt
for kind in guest micro; do
	case $kind in
	guest) label="examples/bench: workloads in guests (seconds)" ;;
	micro) label="Go benchmarks" ;;
	esac
	printf '<details><summary>benchstat: %s</summary>\n\n```\n%s\n```\n\n</details>\n\n' "$label" "$(cat "$kind.txt")" >> summary.md
done
exit $status

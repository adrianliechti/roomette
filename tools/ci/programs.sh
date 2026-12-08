#!/bin/sh
# Builds the guest programs that tools/ci/bench.sh runs besides the
# initramfs's busybox, into DIR: busybox-amd64, Ubuntu's static busybox for
# x86-64, on which examples/bench runs its workloads for an x86-64 guest,
# and the programs of examples/bench/simd/build.sh. It needs Docker.
#
#	sh tools/ci/programs.sh DIR
set -eu
out=$(mkdir -p "$1" && cd "$1" && pwd)
root=$(cd "$(dirname "$0")/../.." && pwd)
sh "$root/examples/bench/simd/build.sh" "$out"
docker run --rm --platform linux/amd64 -v "$out:/out" ubuntu:24.04@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391 sh -euc '
apt-get update -qq >/dev/null
apt-get install -y -qq --no-install-recommends busybox-static >/dev/null
cp "$(command -v busybox)" /out/busybox-amd64
'
ls -l "$out"

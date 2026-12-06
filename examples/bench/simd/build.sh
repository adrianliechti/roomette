#!/bin/sh
# Builds simd.c once for each level of each architecture, static, into DIR:
#
#	sh examples/bench/simd/build.sh DIR
#	go run ./examples/bench -simd DIR simd
#
# amd64-v3 has AVX2, amd64-v4 AVX-512, arm64-v8 AdvSIMD and arm64-sve SVE,
# each as far as the compiler vectorizes with it. The C library picks its
# string functions by what the guest CPU reports, whatever the level.
set -eu
out=$(mkdir -p "$1" && cd "$1" && pwd)
src=$(cd "$(dirname "$0")" && pwd)
docker run --rm -v "$src:/src:ro" -v "$out:/out" ubuntu:24.04@sha256:562111b88caa79c71391c0c4d3c2114a7d5c35915c20561fd893cb1e07929e6b sh -euc '
apt-get update -qq >/dev/null
apt-get install -y -qq --no-install-recommends gcc libc6-dev gcc-aarch64-linux-gnu libc6-dev-arm64-cross >/dev/null
cc="gcc -O3 -static -fno-tree-loop-distribute-patterns"
arm="aarch64-linux-gnu-gcc -O3 -static -fno-tree-loop-distribute-patterns"
$cc -march=x86-64-v3 -o /out/simd-amd64-v3 /src/simd.c
$cc -march=x86-64-v4 -mprefer-vector-width=512 -o /out/simd-amd64-v4 /src/simd.c
$arm -march=armv8-a -o /out/simd-arm64-v8 /src/simd.c
$arm -march=armv8.2-a+sve -o /out/simd-arm64-sve /src/simd.c
'
ls -l "$out"

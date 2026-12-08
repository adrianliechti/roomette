#!/bin/sh
set -eu
cd "$(dirname "$0")/../.."
out=$(mktemp -d ./bundle/.roomette-build.XXXXXXXX)
trap 'rm -rf "$out"' EXIT
docker build --output "type=local,dest=$out" tools/kernel
test -s "$out/roomette.wasm" && test -s "$out/roomette32.wasm"
mv "$out/roomette.wasm" "$out/roomette32.wasm" bundle/
go run ./tools/bundlesum bundle/roomette.sum bundle/roomette.wasm bundle/roomette32.wasm

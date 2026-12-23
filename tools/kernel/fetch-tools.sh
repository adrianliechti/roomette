#!/bin/sh
# Fetch the Wasm optimizer and the guest's BusyBox.
set -eu
fetch() {
    curl -fsSL --retry 3 "$1" -o "$2"
    echo "$3  $2" | sha256sum -c
}
arch=$(uname -m)
case "$arch" in
    aarch64) sha=9dee1c7735f4aaff2a18bd62b6087147f49dff66e709de436ffa7560a208c4df ;;
    x86_64)  sha=1d36402f83ccef82f7d53ed5cc4a1f55b73b4e9e141e469397cdcdc33d46f6dd ;;
    *) echo "unsupported build architecture: $arch" >&2; exit 1 ;;
esac
fetch "https://github.com/WebAssembly/binaryen/releases/download/version_134.a/binaryen-version_134.a-$arch-linux.tar.gz" /tmp/binaryen.tar.gz "$sha"
mkdir -p /opt/binaryen
tar xzf /tmp/binaryen.tar.gz -C /opt/binaryen --strip-components=1

alpine=https://dl-cdn.alpinelinux.org/alpine/v3.25/main/aarch64
mkdir -p /opt/guest
fetch "$alpine/busybox-static-1.38.0-r13.apk" /tmp/busybox.apk 7b67f19e3bda637873475a1e7073c6f5e380ec34e12065865c58b9e308afdbcb
tar xzf /tmp/busybox.apk -C /opt/guest --strip-components=1 bin/busybox.static

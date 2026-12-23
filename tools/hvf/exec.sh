#!/bin/sh
# Signs a program so that macOS lets it use Hypervisor.framework, then runs
# it. For go run and go test, which take an absolute path:
#
#	go test -exec "$PWD/tools/hvf/exec.sh" ./accel/...
set -e
codesign --sign - --force --entitlements "$(dirname "$0")/entitlements.plist" "$1" 2>/dev/null
exec "$@"

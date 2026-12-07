//go:build arm64 || amd64

package host

// shortShare is the share of its memory under which a host, or a cgroup
// that this process is in, runs short (MemoryShort): a tenth.
const shortShare = 10

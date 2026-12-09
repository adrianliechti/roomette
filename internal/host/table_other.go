//go:build (arm64 || amd64) && !darwin && !linux && !windows

package host

// EmptyTable empties a table from MapTable, which never returns one here.
func EmptyTable(b []byte) { clear(b[:cap(b)]) }

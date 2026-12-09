//go:build arm64 || amd64

package host

import "os"

// MapTable returns size bytes of memory that read as zero, for a large
// table of which a program uses a few entries here and there: the system's
// memory, outside of the Go heap, so that a page of it takes memory only
// once something is written to it, and the Go runtime neither clears the
// whole of it when it hands it out nor counts it towards when it next
// collects garbage. EmptyTable gives its pages back, and UnmapTable all of
// it. It fails where the system has no memory to reserve (Reserve).
func MapTable(size int) ([]byte, error) {
	page := os.Getpagesize()
	b, err := Reserve(uint64((size + page - 1) &^ (page - 1)))
	if err != nil {
		return nil, err
	}
	if err := Commit(b); err != nil {
		Release(b)
		return nil, err
	}
	// Huge pages would make each entry that is written take the memory
	// of hundreds of pages around it.
	avoidHuge(b)
	return b[:size], nil
}

// UnmapTable gives back a table from MapTable.
func UnmapTable(b []byte) { Release(b[:cap(b)]) }

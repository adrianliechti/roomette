package roomette

import (
	"context"
	"errors"
	"sync"
)

// A Monitor reads what a running guest's kernel says of itself:
// Config.Monitor. It is for one guest at a time, and for the next once that
// one has ended. The zero Monitor is ready to use.
type Monitor struct {
	mu sync.Mutex
	// stats asks the running guest, and is nil while none runs.
	stats func(context.Context) (MemoryStats, error)
}

// MemoryStats is how a guest's kernel uses its memory, as its balloon's
// driver counts it (virtio 1.2, 5.5.6.3). Sizes are in bytes; the counts
// are since the guest booted.
type MemoryStats struct {
	// Total is the memory that the kernel manages: the guest's, but for
	// what the kernel's code and its table of pages take (MemTotal in
	// /proc/meminfo).
	Total uint64
	// Free is memory that nothing uses (MemFree).
	Free uint64
	// Available is how much more the guest's programs could have without
	// swapping: free memory, and the caches that the kernel would drop for
	// them (MemAvailable).
	Available uint64
	// Caches is the page cache: what the kernel keeps in memory of files,
	// those of its disks and shares and those of tmpfs.
	Caches uint64
	// Faults counts page faults, and MajorFaults those of them that read
	// from a disk or a share.
	Faults      uint64
	MajorFaults uint64
	// OOMKills counts the programs that the kernel ended because memory
	// ran out.
	OOMKills uint64
	// AllocStalls counts the allocations that waited for the kernel to
	// reclaim memory.
	AllocStalls uint64
	// SwapIn and SwapOut are how much the guest read from its swap and
	// wrote to it, where it has one.
	SwapIn  uint64
	SwapOut uint64
}

// The errors of MemoryStats.
var (
	// ErrNoGuest is for a Monitor that no running guest has.
	ErrNoGuest = errors.New("roomette: no guest runs with the monitor")
	// ErrNoStats is for a guest whose kernel sends no statistics: before
	// it found its balloon, or with a driver that has none, or once it let
	// go of the device.
	ErrNoStats = errors.New("roomette: the guest's kernel sends no memory statistics")
)

// MemoryStats asks the running guest's kernel how it uses its memory, and
// waits for its answer, which takes a few milliseconds, or until ctx ends.
func (m *Monitor) MemoryStats(ctx context.Context) (MemoryStats, error) {
	m.mu.Lock()
	stats := m.stats
	m.mu.Unlock()
	if stats == nil {
		return MemoryStats{}, ErrNoGuest
	}
	return stats(ctx)
}

// attach gives the monitor the guest that Run starts, which asks with
// stats.
func (m *Monitor) attach(stats func(context.Context) (MemoryStats, error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stats != nil {
		return errors.New("roomette: Config.Monitor is another running guest's")
	}
	m.stats = stats
	return nil
}

// detach takes the guest that ended away from the monitor.
func (m *Monitor) detach() {
	m.mu.Lock()
	m.stats = nil
	m.mu.Unlock()
}

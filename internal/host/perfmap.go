package host

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/adrianliechti/roomette/internal/settings"
)

// PerfMap is the setting perfmap. Then the code that the
// process makes is named in /tmp/perf-PID.map, which Linux perf and other
// profilers (samply, for one) read for code that no file has: the kernel's
// functions as "kernel:NAME", and each block of translated guest code as
// "arm64:ADDRESS" or "x86-64:ADDRESS", by the guest's address of its first
// instruction. A code cache that is full starts over, and an address may
// then have had several names: the profiler picks one of them.
var PerfMap = settings.Get().PerfMap

var perf struct {
	mu sync.Mutex
	// +checklocks:mu
	w *bufio.Writer
	// +checklocks:mu
	failed bool
}

// NameCode names the code at [start, start+size) in the map, if PerfMap.
func NameCode(start uintptr, size int, name string) {
	if PerfMap {
		NameCodes(func(add func(uintptr, int, string)) { add(start, size, name) })
	}
}

// NameCodes names the code that names calls add with, at once.
func NameCodes(names func(add func(start uintptr, size int, name string))) {
	if !PerfMap {
		return
	}
	perf.mu.Lock()
	defer perf.mu.Unlock()
	if perf.w == nil {
		if perf.failed {
			return
		}
		dir := "/tmp"
		if runtime.GOOS == "windows" {
			dir = os.TempDir()
		}
		f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("perf-%d.map", os.Getpid())), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
		if err != nil {
			perf.failed = true
			fmt.Fprintln(os.Stderr, "roomette: perf map:", err)
			return
		}
		perf.w = bufio.NewWriterSize(f, 64<<10)
	}
	w := perf.w
	names(func(start uintptr, size int, name string) {
		if size > 0 {
			fmt.Fprintf(w, "%x %x %s\n", start, size, name)
		}
	})
	// A profiler reads the map when the process has ended, which may be
	// any time.
	w.Flush()
}

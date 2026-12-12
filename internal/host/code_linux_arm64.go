package host

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// Linux maps memory writable and executable at once, unless a security
// policy forbids it; MapCode then fails and the engine is not used.
func MapCode(size int) ([]byte, error) {
	b, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE|unix.PROT_EXEC, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err == nil {
		// Of huge pages where the system has them, as the guest's
		// memory is: translated code jumps all over it.
		PreferHuge(b)
	}
	return b, err
}

func UnmapCode(b []byte) { unix.Munmap(b) }

func BeginWrite() {}

func EndWrite(p unsafe.Pointer, n int) { flushICache(uintptr(p), uintptr(n)) }

// flushICache makes the processor fetch [start, start+n) again.
func flushICache(start, n uintptr)

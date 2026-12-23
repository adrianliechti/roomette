//go:build arm64 || amd64

package roomette

import (
	"github.com/adrianliechti/roomette/internal/guest"
	"github.com/adrianliechti/roomette/internal/mmu"
)

// mirrorTier runs guest code the way the browser host does
// (internal/guest): on the interpreters, with a copy of the kernel's memory
// that a mirror keeps, fetched a page at a time and written back after each
// call. ROOMETTE_DEBUG=interpret=mirror selects it, to test that path on a native host.
type mirrorTier struct {
	mem, copy []byte
	mirror    *mmu.Mirror
	cpu       *guest.CPU
}

func newMirrorTier(mem []byte, clock func() uint64) *mirrorTier {
	t := &mirrorTier{mem: mem, copy: make([]byte, len(mem))}
	t.mirror = mmu.NewMirror(uint64(len(mem))>>12, func(p uint64) {
		copy(t.copy[p<<12:][:1<<12], t.mem[p<<12:])
	})
	t.cpu = guest.New(t.copy, t.mirror)
	t.cpu.SetClock(clock)
	return t
}

// call runs f on a copy that is current, and writes back what it changed.
func (t *mirrorTier) call(f func()) {
	t.mirror.Begin()
	f()
	for _, p := range t.mirror.Written {
		copy(t.mem[p<<12:][:1<<12], t.copy[p<<12:])
	}
}

package mmu

import (
	"sync/atomic"
	"unsafe"
)

// The interpreters run the guest's atomic instructions with these: the
// kernel's other CPUs, and the guest's, read and write the memory at the
// same time, with the host's atomic instructions.

// Aligned reports whether p, the first of n bytes of guest memory, is where
// the host has atomic accesses of n bytes: n is 1, 2, 4 or 8, and p a
// multiple of it.
func Aligned(p *byte, n int) bool {
	return n > 0 && n <= 8 && n&(n-1) == 0 && uintptr(unsafe.Pointer(p))&uintptr(n-1) == 0
}

// Load reads the n bytes at p, which is Aligned, in one access, which
// nothing after it passes: one or two bytes in the four around them.
func Load(p *byte, n int) uint64 {
	switch n {
	case 8:
		return atomic.LoadUint64((*uint64)(unsafe.Pointer(p)))
	case 4:
		return uint64(atomic.LoadUint32((*uint32)(unsafe.Pointer(p))))
	}
	at := uintptr(unsafe.Pointer(p)) & 3
	w := atomic.LoadUint32((*uint32)(unsafe.Add(unsafe.Pointer(p), -int(at))))
	return uint64(w>>(8*at)) & (1<<(8*n) - 1)
}

// Store writes the n bytes at p, which is Aligned, in one access, and has
// them in memory before the next load reads.
func Store(p *byte, n int, v uint64) {
	switch n {
	case 8:
		atomic.StoreUint64((*uint64)(unsafe.Pointer(p)), v)
	case 4:
		atomic.StoreUint32((*uint32)(unsafe.Pointer(p)), uint32(v))
	default:
		for !CompareAndSwap(p, n, Load(p, n), v) {
		}
	}
}

// CompareAndSwap makes the n bytes at p, which is Aligned, the low ones of
// to if they are those of from, and reports whether it did. Nothing else
// that reads or writes them sees a step in between.
func CompareAndSwap(p *byte, n int, from, to uint64) bool {
	switch n {
	case 8:
		return atomic.CompareAndSwapUint64((*uint64)(unsafe.Pointer(p)), from, to)
	case 4:
		return atomic.CompareAndSwapUint32((*uint32)(unsafe.Pointer(p)), uint32(from), uint32(to))
	}
	// One or two bytes of four that the host has an atomic access for:
	// the four change at once, and only if the others are still what they
	// were, so that nobody's store to those is lost.
	at := uintptr(unsafe.Pointer(p)) & 3
	word := (*uint32)(unsafe.Add(unsafe.Pointer(p), -int(at)))
	shift := 8 * at
	mask := (uint32(1)<<(8*n) - 1) << shift
	for {
		w := atomic.LoadUint32(word)
		if w&mask != uint32(from)<<shift&mask {
			return false
		}
		if atomic.CompareAndSwapUint32(word, w, w&^mask|uint32(to)<<shift&mask) {
			return true
		}
	}
}

// Update replaces the bytes of guest memory in a and then b, at most eight
// in all, with what next makes of them, or leaves them if next says so, and
// returns what they were. The guest's other CPUs see no step in between:
// the host has an atomic access for most such bytes, and for the rest (a
// misaligned access, or one of two pages) nothing else of the guest runs
// meanwhile (Alone).
func (s *Space) Update(a, b []byte, next func(old uint64) (v uint64, store bool)) (old uint64) {
	n := len(a) + len(b)
	if len(b) == 0 && Aligned(&a[0], n) {
		for {
			old = Load(&a[0], n)
			v, store := next(old)
			if !store || CompareAndSwap(&a[0], n, old, v) {
				return old
			}
		}
	}
	s.Alone(func() {
		var buf [8]byte
		copy(buf[copy(buf[:], a):], b)
		for i, c := range buf {
			old |= uint64(c) << (8 * i)
		}
		if v, store := next(old); store {
			for i := range buf {
				buf[i] = byte(v >> (8 * i))
			}
			copy(b, buf[copy(a, buf[:n]):n])
		}
	})
	return old
}

// Alone runs f while no other CPU of the guest runs guest code, if the
// guest has other CPUs (OnAlone).
func (s *Space) Alone(f func()) {
	if s.alone != nil {
		s.alone(f)
	} else {
		f()
	}
}

// OnAlone names what runs a function while the guest's other CPUs run no
// guest code.
func (s *Space) OnAlone(alone func(f func())) { s.alone = alone }

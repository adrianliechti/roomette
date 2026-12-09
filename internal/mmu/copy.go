package mmu

import "unsafe"

// Copy is copy for guest memory that a CPU reads or writes as the guest's
// processor would: every byte is read once and stored once, the lower
// ones first, and one, two, four or eight bytes in one access of the
// host's, as far as its processor has one for any address.
//
// Go's copy makes a short one of whatever is fastest: of two accesses that
// overlap, or of the same access twice (a byte on x86-64; two, four or
// eight on ARM64), or of two halves (two bytes on x86-64). A store that
// reaches memory twice undoes the store that another CPU of the guest made
// in between, which that CPU may have made because it saw the first: a
// lock that a plain store releases is then released a second time, in the
// hands of the CPU that took it. A store in halves another CPU sees half
// of. Up to 64 bytes are copied here, which is every access of one
// instruction but those that repeat or that save a processor's state, and
// more than that as copy does.
//
// Where dst and src overlap, dst is the lower one.
func Copy(dst, src []byte) int {
	n := min(len(dst), len(src))
	// An access that lies in one page has nothing for the next: no call
	// for that, as copy makes none.
	if n != 0 {
		copyBytes(unsafe.Pointer(unsafe.SliceData(dst)), unsafe.Pointer(unsafe.SliceData(src)), n)
	}
	return n
}

// copyBytes is Copy of n bytes, which are more than none.
func copyBytes(d, s unsafe.Pointer, n int) {
	// The accesses of general registers first, which are most.
	switch {
	case n == 8:
		*(*uint64)(d) = *(*uint64)(s)
	case n == 4:
		*(*uint32)(d) = *(*uint32)(s)
	case n == 1:
		*(*byte)(d) = *(*byte)(s)
	case n == 2:
		*(*uint16)(d) = *(*uint16)(s)
	case n == 16:
		*(*[16]byte)(d) = *(*[16]byte)(s)
	case n == 32:
		*(*[16]byte)(d) = *(*[16]byte)(s)
		*(*[16]byte)(unsafe.Add(d, 16)) = *(*[16]byte)(unsafe.Add(s, 16))
	case n == 64:
		*(*[16]byte)(d) = *(*[16]byte)(s)
		*(*[16]byte)(unsafe.Add(d, 16)) = *(*[16]byte)(unsafe.Add(s, 16))
		*(*[16]byte)(unsafe.Add(d, 32)) = *(*[16]byte)(unsafe.Add(s, 32))
		*(*[16]byte)(unsafe.Add(d, 48)) = *(*[16]byte)(unsafe.Add(s, 48))
	case n > 64:
		copy(unsafe.Slice((*byte)(d), n), unsafe.Slice((*byte)(s), n))
	default:
		copyWords(d, s, n)
	}
}

// copyWords is Copy for n bytes that are neither one access nor a vector:
// sixteen at a time, and then eight, four, two and one of what is left.
func copyWords(d, s unsafe.Pointer, n int) {
	off := 0
	for n-off >= 16 {
		*(*[16]byte)(unsafe.Add(d, off)) = *(*[16]byte)(unsafe.Add(s, off))
		off += 16
	}
	if n&8 != 0 {
		*(*uint64)(unsafe.Add(d, off)) = *(*uint64)(unsafe.Add(s, off))
		off += 8
	}
	if n&4 != 0 {
		*(*uint32)(unsafe.Add(d, off)) = *(*uint32)(unsafe.Add(s, off))
		off += 4
	}
	if n&2 != 0 {
		*(*uint16)(unsafe.Add(d, off)) = *(*uint16)(unsafe.Add(s, off))
		off += 2
	}
	if n&1 != 0 {
		*(*byte)(unsafe.Add(d, off)) = *(*byte)(unsafe.Add(s, off))
	}
}

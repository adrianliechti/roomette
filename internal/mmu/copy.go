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
	// The accesses of general registers first, which are most.
	switch {
	case n == 8:
		*(*uint64)(unsafe.Pointer(&dst[0])) = *(*uint64)(unsafe.Pointer(&src[0]))
	case n == 4:
		*(*uint32)(unsafe.Pointer(&dst[0])) = *(*uint32)(unsafe.Pointer(&src[0]))
	case n == 1:
		dst[0] = src[0]
	case n == 2:
		*(*uint16)(unsafe.Pointer(&dst[0])) = *(*uint16)(unsafe.Pointer(&src[0]))
	case n == 16:
		*(*[16]byte)(unsafe.Pointer(&dst[0])) = *(*[16]byte)(unsafe.Pointer(&src[0]))
	case n == 32:
		d, s := unsafe.Pointer(&dst[0]), unsafe.Pointer(&src[0])
		*(*[16]byte)(d) = *(*[16]byte)(s)
		*(*[16]byte)(unsafe.Add(d, 16)) = *(*[16]byte)(unsafe.Add(s, 16))
	case n == 64:
		d, s := unsafe.Pointer(&dst[0]), unsafe.Pointer(&src[0])
		*(*[16]byte)(d) = *(*[16]byte)(s)
		*(*[16]byte)(unsafe.Add(d, 16)) = *(*[16]byte)(unsafe.Add(s, 16))
		*(*[16]byte)(unsafe.Add(d, 32)) = *(*[16]byte)(unsafe.Add(s, 32))
		*(*[16]byte)(unsafe.Add(d, 48)) = *(*[16]byte)(unsafe.Add(s, 48))
	case n > 64:
		return copy(dst, src)
	case n > 0:
		copyWords(unsafe.Pointer(&dst[0]), unsafe.Pointer(&src[0]), n)
	}
	return n
}

// copyWords is Copy for n bytes that are neither one access nor a vector:
// sixteen at a time, and then eight, four, two and one of what is left.
func copyWords(d, s unsafe.Pointer, n int) {
	for ; n >= 16; n -= 16 {
		*(*[16]byte)(d) = *(*[16]byte)(s)
		d, s = unsafe.Add(d, 16), unsafe.Add(s, 16)
	}
	if n&8 != 0 {
		*(*uint64)(d) = *(*uint64)(s)
		d, s = unsafe.Add(d, 8), unsafe.Add(s, 8)
	}
	if n&4 != 0 {
		*(*uint32)(d) = *(*uint32)(s)
		d, s = unsafe.Add(d, 4), unsafe.Add(s, 4)
	}
	if n&2 != 0 {
		*(*uint16)(d) = *(*uint16)(s)
		d, s = unsafe.Add(d, 2), unsafe.Add(s, 2)
	}
	if n&1 != 0 {
		*(*byte)(d) = *(*byte)(s)
	}
}

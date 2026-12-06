//go:build arm64 || amd64

package a64

import "encoding/binary"

// The engine's part in translated loads and stores of SVE. Their addresses
// come from forms that access does not decode, so the code that missed the
// table leaves the guest address of the access in slotAux, and its size is
// sveSpan's. Whether an access faults is the reference's to say: an
// inactive element does not, nor does an element of LDFF1 after the first
// or one of LDNF1. An access that spans two pages that the table can have
// both of is made here; any other miss that the table cannot take is the
// reference's, with no fault raised here.

// sveMem says whether inst is of SVE's loads and stores, which are all of
// SVE with bit 31 set.
func sveMem(inst uint32) bool { return inst&0x9e000000 == 0x84000000 }

// sveSpan is the bytes from the address of a contiguous load or store of
// SVE to the end of what it may access, with vectors of 128 bits, and
// whether it stores: 0 for one that the translators leave to the
// reference.
func sveSpan(inst uint32) (n uint64, store bool) {
	switch {
	case inst&0xffc0e010 == 0xe5800000: // STR of a predicate
		return 2, true
	case inst&0xffc0e000 == 0xe5804000: // STR of a vector
		return 16, true
	case inst&0xfe00e000 == 0xe4004000 || inst&0xfe10e000 == 0xe400e000: // ST1 of scalar plus scalar or immediate
		msz, esz := inst>>23&3, inst>>21&3
		if esz < msz {
			return 0, true
		}
		return 16 >> (esz - msz), true
	case inst&0xffc0e010 == 0x85800000: // LDR of a predicate
		return 2, false
	case inst&0xffc0e000 == 0x85804000: // LDR of a vector
		return 16, false
	case inst&0xfe408000 == 0x84408000: // LD1R*
		mb, _, _ := dtype(inst>>21&12 | inst>>13&3)
		return uint64(mb / 8), false
	case inst&0xfe00c000 == 0xa4004000 || inst&0xfe00e000 == 0xa400a000: // LD1, LDFF1 of scalar plus scalar; LD1, LDNF1 of scalar plus immediate
		mb, eb, _ := dtype(inst >> 21 & 15)
		return uint64(lanes(eb)) * uint64(mb/8), false
	}
	return 0, false
}

// fillSVE is fill for a load or store of SVE.
func (e *Engine) fillSVE(regs []byte, d *exitDesc) uintptr {
	va := e.st.pre[slotAux]
	n, store := sveSpan(d.inst)
	if n == 0 {
		return 0
	}
	defer func() { e.faulted = false }()
	if va>>12 != (va+n-1)>>12 {
		if d.after != 0 && e.sveStraddle(regs, d.inst, va) {
			e.Stats.Straddles++
			return d.after
		}
		return 0
	}
	if e.fillPage(memOp{Store: store}, va, d.inst) {
		return d.resume
	}
	return 0
}

// sveStraddle makes a load or store of sveSpan that spans two pages, as
// straddle does those of DecodeMem: only where translated code could make
// all of it through an entry of each page, so that no element faults, and
// a first-fault or no-fault load is LD1.
func (e *Engine) sveStraddle(regs []byte, inst uint32, va uint64) bool {
	n, store := sveSpan(inst)
	if inst&0xfe00e000 == 0xa4006000 || inst&0xfe10e000 == 0xa410a000 {
		return false // LDFF1, LDNF1: the reference's, which loads none from the second page
	}
	first, second := e.spanned(memOp{Store: store}, inst, va, int(n))
	if first == nil {
		return false
	}
	at := func(o uint32) *byte {
		if o < uint32(len(first)) {
			return &first[o]
		}
		return &second[o-uint32(len(first))]
	}
	regs = regs[:regsFrame] // the predicates too
	z := regs[RegV+16*(inst&31):][:16]
	pg := binary.LittleEndian.Uint16(regs[RegP+2*(inst>>10&7):])
	switch {
	case inst&0xffc0e010 == 0x85800000, inst&0xffc0e010 == 0xe5800000: // LDR, STR of a predicate
		p := regs[RegP+2*(inst&15):][:2]
		for o := range uint32(2) {
			if store {
				*at(o) = p[o]
			} else {
				p[o] = *at(o)
			}
		}
	case inst&0xffc0e000 == 0x85804000, inst&0xffc0e000 == 0xe5804000: // of a vector
		for o := range uint32(16) {
			if store {
				*at(o) = z[o]
			} else {
				z[o] = *at(o)
			}
		}
	case store: // ST1: the low bytes of each active element
		mb, eb := uint32(8)<<(inst>>23&3), uint32(8)<<(inst>>21&3)
		for k := range uint32(lanes(eb)) {
			if active(pg, int(k), eb) {
				for b := range mb / 8 {
					*at(k*mb/8 + b) = z[k*eb/8+b]
				}
			}
		}
	default: // LD1R, LD1, LDFF1, LDNF1: inactive elements zero
		dt, one := inst>>21&15, false
		if inst&0xfe408000 == 0x84408000 {
			dt, one = inst>>21&12|inst>>13&3, true
		}
		mb, eb, signed := dtype(dt)
		var out [16]byte
		for k := range uint32(lanes(eb)) {
			if !active(pg, int(k), eb) {
				continue
			}
			from, v := k*mb/8, uint64(0)
			if one {
				from = 0
			}
			for b := range mb / 8 {
				v |= uint64(*at(from + b)) << (8 * b)
			}
			if signed {
				v = Sextend(v, uint(mb))
			}
			for b := range eb / 8 {
				out[k*eb/8+b] = byte(v >> (8 * b))
			}
		}
		copy(z, out[:])
	}
	return true
}

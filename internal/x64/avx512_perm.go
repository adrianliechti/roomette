package x64

import (
	"math/bits"

	x "golang.org/x/arch/x86/x86asm"
)

// The instructions of AVX-512 that move elements across a whole vector:
// permutes by a vector of indexes, alignment, shuffles of 128-bit lanes,
// VDBPSADBW, compression and expansion, and gathers and scatters.

// evexPermute runs the permutes of AVX-512 with three vector operands and
// VALIGN, VSHUF of lanes and VDBPSADBW, which have a constant too.
func (c *CPU) evexPermute() bool {
	i := c.inst
	a := i.Args
	n := int(evexOf(i).elem)
	d, ok := c.vread(a[0]) // VPERMI2 and VPERMT2 read the destination
	h, ok2 := c.vread(a[1])
	w, ok3 := c.vread(a[2])
	if !ok || !ok2 || !ok3 {
		return false
	}
	var imm int
	if t, constant := a[3].(x.Imm); constant {
		imm = int(t)
	}
	_, size, _ := VectorReg(a[0])
	count := size / n
	var out vec
	switch i.Op {
	case x.VPERMW, x.VPERMQ, x.VPERMPD:
		// The indexes in the first source, the table in the second.
		for j := range count {
			k := int(lane(h[j*n:], n)) & (count - 1)
			copy(out[j*n:j*n+n], w[k*n:])
		}
	case x.VPERMI2W, x.VPERMI2D, x.VPERMI2Q, x.VPERMI2PS, x.VPERMI2PD,
		x.VPERMT2W, x.VPERMT2D, x.VPERMT2Q, x.VPERMT2PS, x.VPERMT2PD:
		// Two tables: VPERMI2 has the indexes in the destination and the
		// tables in the sources, VPERMT2 the indexes in the first source
		// and the tables in the destination and the second source. The
		// bit above an index says which.
		idx, first := d, h
		switch i.Op {
		case x.VPERMT2W, x.VPERMT2D, x.VPERMT2Q, x.VPERMT2PS, x.VPERMT2PD:
			idx, first = h, d
		}
		for j := range count {
			k := int(lane(idx[j*n:], n))
			table := first
			if k&count != 0 {
				table = w
			}
			k &= count - 1
			copy(out[j*n:j*n+n], table[k*n:])
		}
	case x.VALIGND, x.VALIGNQ:
		// The second source with the first above it, shifted right by the
		// elements that the constant says.
		var both [128]byte
		copy(both[:size], w[:size])
		copy(both[size:], h[:size])
		k := imm & (count - 1)
		copy(out[:size], both[k*n:])
	case x.VSHUFF32X4, x.VSHUFF64X2, x.VSHUFI32X4, x.VSHUFI64X2:
		// The lower half of the lanes from the first source and the upper
		// from the second, each as a field of the constant says.
		lanes := size / 16
		field := bits.Len(uint(lanes - 1))
		for j := range lanes {
			src := h
			if j >= lanes/2 {
				src = w
			}
			k := imm >> (j * field) & (lanes - 1)
			copy(out[16*j:16*j+16], src[16*k:])
		}
	case x.VDBPSADBW:
		// The doublewords of each lane of the second source shuffled as
		// PSHUFD does, then in each quadword four sums of differences of
		// four bytes of the first source and of those.
		var t vec
		for j := 0; j < size; j += 16 {
			for e := range 4 {
				k := imm >> (2 * e) & 3
				copy(t[j+4*e:j+4*e+4], w[j+4*k:])
			}
		}
		sad := func(s, t []byte) uint64 {
			var sum uint64
			for k := range 4 {
				sum += uint64(max(s[k], t[k]) - min(s[k], t[k]))
			}
			return sum
		}
		for j := 0; j < size; j += 8 {
			s, u := h[j:j+8], t[j:j+8]
			setLane(out[j:], 2, sad(s[0:], u[0:]))
			setLane(out[j+2:], 2, sad(s[0:], u[1:]))
			setLane(out[j+4:], 2, sad(s[4:], u[2:]))
			setLane(out[j+6:], 2, sad(s[4:], u[3:]))
		}
	default:
		return false
	}
	return c.vwrite(a[0], out)
}

// evexCompress runs VCOMPRESS and VPCOMPRESS, which put the elements that
// the opmask selects one after the other at the low end of the
// destination, the rest of a register zeros or, with merging, as it was;
// and VEXPAND and VPEXPAND, which take as many from the low end of the
// source into those elements. Of memory they access only those elements.
func (c *CPU) evexCompress() bool {
	i := c.inst
	a := i.Args
	n := int(evexOf(i).elem)
	m := bits.OnesCount64(c.active)
	var out vec
	switch i.Op {
	case x.VCOMPRESSPS, x.VCOMPRESSPD, x.VPCOMPRESSD, x.VPCOMPRESSQ:
		s, ok := c.vread(a[1])
		if !ok {
			return false
		}
		k := 0
		for j := range c.elements {
			if c.active>>j&1 != 0 {
				copy(out[k*n:k*n+n], s[j*n:])
				k++
			}
		}
		if mem, ok := a[0].(x.Mem); ok {
			va := c.address(mem, true)
			switch {
			case evexMask(i) == 0:
				c.transfer(va, out[:m*n], true)
			case m > 0 && c.storable(va, va+uint64(m*n-1)):
				c.transfer(va, out[:m*n], true)
			}
			return true
		}
		r, size, _ := VectorReg(a[0])
		z := &c.r.zmm[r]
		if !i.Zeroing {
			copy(out[m*n:size], z[m*n:])
		}
		copy(z[:size], out[:size])
		clear(z[size:])
		return true
	}
	var s vec
	if mem, ok := a[1].(x.Mem); ok {
		if m > 0 && !c.transfer(c.address(mem, true), s[:m*n], false) {
			return false
		}
	} else if s, ok = c.vread(a[1]); !ok {
		return false
	}
	k := 0
	for j := range c.elements {
		if c.active>>j&1 != 0 {
			copy(out[j*n:j*n+n], s[k*n:])
			k++
		}
	}
	return c.vwrite(a[0], out)
}

// evexGather runs the gathers and scatters of AVX-512: of each element that
// the opmask selects, from the lowest up, a load into the data register or
// a store from it at the base and displacement of the memory operand plus
// the element's index in the vector register of indexes times the scale,
// and its bit of the opmask cleared. An access that faults leaves the
// elements below it done and their bits clear, the others as they were.
// A gather makes the data register zeros above the vector length as it
// loads an element, and above its elements at the end; the bits of the
// opmask above the elements become zeros only at the end.
func (c *CPU) evexGather() bool {
	i := c.inst
	a := i.Args
	n := int(evexOf(i).elem)
	mem, data, scatter := x.Mem{}, a[0], false
	if m, ok := a[0].(x.Mem); ok {
		mem, data, scatter = m, a[1], true
	} else {
		mem = a[1].(x.Mem)
	}
	w := 4 // an index
	switch i.Op {
	case x.VPGATHERQD, x.VPGATHERQQ, x.VGATHERQPS, x.VGATHERQPD, x.VPSCATTERQD, x.VPSCATTERQQ, x.VSCATTERQPS, x.VSCATTERQPD:
		w = 8
	}
	r := c.r
	idx, _, _ := VectorReg(mem.Index)
	index := r.zmm[idx]
	reg, _, _ := VectorReg(data)
	src := r.zmm[reg]
	k := &r.k[evexMask(i)]
	base := mem
	base.Index, base.Scale = 0, 0
	at := c.address(base, false)
	segment := c.address(base, true) - at
	for j := range c.elements {
		if *k>>j&1 == 0 {
			continue
		}
		va := at + uint64(signed(lane(index[j*w:], w), w))*uint64(mem.Scale)
		if i.AddrSize == 32 {
			va = uint64(uint32(va))
		}
		va += segment
		if scatter {
			if !c.transfer(va, src[j*n:j*n+n], true) {
				return true
			}
		} else {
			var e [8]byte
			if !c.transfer(va, e[:n], false) {
				return true
			}
			copy(r.zmm[reg][j*n:], e[:n])
			clear(r.zmm[reg][evexVL(i):])
		}
		*k &^= 1 << j
	}
	*k &= 1<<c.elements - 1
	if !scatter {
		clear(r.zmm[reg][c.elements*n:])
	}
	return true
}

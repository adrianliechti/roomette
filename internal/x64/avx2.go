package x64

import (
	x "golang.org/x/arch/x86/x86asm"
)

// The instructions of AVX and AVX2 that move elements across lanes or
// by masks and indexes: broadcasts, the inserts, extracts and permutes of
// lanes and elements, blends of doublewords, shifts by a count for each
// element, masked loads and stores and gathers. Those that AVX-512 has
// too run here at its lengths and with its elements of words.

func (c *CPU) avx2() bool {
	i := c.inst
	a, b, d := i.Args[0], i.Args[1], i.Args[2]
	_, size, _ := VectorReg(a)
	imm := func(arg x.Arg) int { return int(byte(c.read(arg, 1))) }
	var out vec
	switch i.Op {
	case x.VBROADCASTSS, x.VBROADCASTSD, x.VPBROADCASTB, x.VPBROADCASTW, x.VPBROADCASTD, x.VPBROADCASTQ,
		x.VBROADCASTF128, x.VBROADCASTI128:
		n := elementBytes(i.Op)
		s, ok := c.vread(b)
		if !ok {
			return false
		}
		for j := 0; j < size; j += n {
			copy(out[j:j+n], s[:n])
		}
	case x.VINSERTF128, x.VINSERTI128:
		h, ok := c.vread(b)
		s, ok2 := c.vread(d)
		if !ok || !ok2 {
			return false
		}
		out = h
		copy(out[16*(imm(i.Args[3])&1):], s[:16])
	case x.VEXTRACTF128, x.VEXTRACTI128:
		s, ok := c.vread(b)
		if !ok {
			return false
		}
		copy(out[:16], s[16*(imm(d)&1):])
	case x.VPERM2F128, x.VPERM2I128:
		h, ok := c.vread(b)
		s, ok2 := c.vread(d)
		if !ok || !ok2 {
			return false
		}
		k := imm(i.Args[3])
		from := [4][]byte{h[:16], h[16:], s[:16], s[16:]}
		for half := range 2 {
			sel := k >> (4 * half)
			if sel&8 == 0 {
				copy(out[16*half:], from[sel&3])
			}
		}
	case x.VPERMILPS, x.VPERMILPD:
		// By a constant (V W I) or by the elements of a register or
		// memory (V H W), within each lane.
		n := 4
		if i.Op == x.VPERMILPD {
			n = 8
		}
		var s, sel vec
		var ok bool
		_, constant := d.(x.Imm)
		if constant {
			s, ok = c.vread(b)
			k := imm(d)
			for j := 0; j < size/n; j++ {
				if n == 4 {
					sel[4*j] = byte(k >> (2 * (j % 4)) & 3)
				} else {
					sel[8*j] = byte(k >> (j % 8) & 1 << 1)
				}
			}
		} else {
			s, ok = c.vread(b)
			if ok {
				sel, ok = c.vread(d)
			}
		}
		if !ok {
			return false
		}
		for j := 0; j < size/n; j++ {
			base := j * n &^ 15
			k := int(sel[j*n]) & 3
			if n == 8 {
				k = int(sel[j*n]) >> 1 & 1
			}
			copy(out[j*n:j*n+n], s[base+k*n:])
		}
	case x.VPERMD, x.VPERMPS:
		idx, ok := c.vread(b)
		s, ok2 := c.vread(d)
		if !ok || !ok2 {
			return false
		}
		for j := range size / 4 {
			k := int(idx[4*j]) & (size/4 - 1)
			copy(out[4*j:4*j+4], s[4*k:])
		}
	case x.VPERMQ, x.VPERMPD:
		// By a constant, within each half of a ZMM register.
		s, ok := c.vread(b)
		if !ok {
			return false
		}
		k := imm(d)
		for j := range size / 8 {
			from := j&^3 | k>>(2*(j&3))&3
			copy(out[8*j:8*j+8], s[8*from:])
		}
	case x.VPBLENDD:
		h, ok := c.vread(b)
		s, ok2 := c.vread(d)
		if !ok || !ok2 {
			return false
		}
		k := imm(i.Args[3])
		out = h
		for j := 0; j < size/4; j++ {
			if k&(1<<j) != 0 {
				copy(out[4*j:4*j+4], s[4*j:])
			}
		}
	case x.VPSLLVW, x.VPSLLVD, x.VPSLLVQ, x.VPSRLVW, x.VPSRLVD, x.VPSRLVQ, x.VPSRAVW, x.VPSRAVD, x.VPSRAVQ:
		h, ok := c.vread(b)
		s, ok2 := c.vread(d)
		if !ok || !ok2 {
			return false
		}
		n := 4
		switch i.Op {
		case x.VPSLLVW, x.VPSRLVW, x.VPSRAVW:
			n = 2
		case x.VPSLLVQ, x.VPSRLVQ, x.VPSRAVQ:
			n = 8
		}
		for j := 0; j < size; j += n {
			v, count := lane(h[j:], n), lane(s[j:], n)
			switch i.Op {
			case x.VPSRAVW, x.VPSRAVD, x.VPSRAVQ:
				v = uint64(signed(v, n) >> min(count, 63))
			case x.VPSLLVW, x.VPSLLVD, x.VPSLLVQ:
				v = v << min(count, 63)
				if count >= uint64(8*n) {
					v = 0
				}
			default:
				v = v >> min(count, 63)
				if count >= uint64(8*n) {
					v = 0
				}
			}
			setLane(out[j:], n, v)
		}
	case x.VMASKMOVPS, x.VMASKMOVPD, x.VPMASKMOVD, x.VPMASKMOVQ:
		return c.vexMasked()
	case x.VPGATHERDD, x.VPGATHERDQ, x.VPGATHERQD, x.VPGATHERQQ,
		x.VGATHERDPS, x.VGATHERDPD, x.VGATHERQPS, x.VGATHERQPD:
		return c.gather()
	default:
		return false
	}
	return c.vwrite(a, out)
}

// vexMasked is VMASKMOV and VPMASKMOV: a load (V H M) of the elements whose
// element in the mask H has its top bit set, and zeros for the others, or
// a store (M H V) of those elements. Only those elements are accessed: one
// that the mask leaves out cannot fault. A store that faults stores
// nothing.
func (c *CPU) vexMasked() bool {
	i := c.inst
	n := 4
	if i.Op == x.VMASKMOVPD || i.Op == x.VPMASKMOVQ {
		n = 8
	}
	m, ok := c.vread(i.Args[1])
	if !ok {
		return false
	}
	mem, store := i.Args[0].(x.Mem)
	if !store {
		mem = i.Args[2].(x.Mem)
	}
	va := c.address(mem, true)
	size := i.MemBytes
	if !store {
		var out vec
		for j := 0; j < size; j += n {
			if m[j+n-1]&0x80 != 0 && !c.transfer(va+uint64(j), out[j:j+n], false) {
				return true
			}
		}
		return c.vwrite(i.Args[0], out)
	}
	v, ok := c.vread(i.Args[2])
	if !ok {
		return false
	}
	for _, write := range []bool{false, true} {
		for j := 0; j < size; j += n {
			if m[j+n-1]&0x80 == 0 {
				continue
			}
			if write {
				c.transfer(va+uint64(j), v[j:j+n], true)
			} else if _, _, ok := c.xarea(va+uint64(j), n, 1); !ok {
				return true
			}
		}
	}
	return true
}

// gather loads the elements that the mask (VEX.vvvv) has the top bit set
// for, each from the base and displacement of the memory operand plus its
// index in the vector of indexes times the scale, into the destination,
// and clears the mask. It goes from the lowest element up, clearing each
// element of the mask as it loads it: an access that faults leaves the
// elements below it loaded and their mask clear, the others as they were,
// and the instruction then starts again where it stopped. Only at the end
// do the parts of the destination and the mask above the elements become
// zeros. That is what an AMD EPYC does (testdata/gatherprobe.c); the
// manual's pseudo-code also makes each element of the mask all ones or
// zeros before it starts.
func (c *CPU) gather() bool {
	i := c.inst
	n := i.MemBytes // an element
	mem := i.Args[1].(x.Mem)
	idx, _, _ := VectorReg(mem.Index)
	_, indexSize, _ := VectorReg(mem.Index)
	dst, dstSize, _ := VectorReg(i.Args[0])
	msk, _, _ := VectorReg(i.Args[2])
	w := 4 // an index
	switch i.Op {
	case x.VPGATHERQD, x.VPGATHERQQ, x.VGATHERQPS, x.VGATHERQPD:
		w = 8
	}
	count := min(dstSize/n, indexSize/w)
	r := c.r
	index := r.zmm[idx]
	base := mem
	base.Index, base.Scale = 0, 0
	at := c.address(base, false)
	segment := c.address(base, true) - at
	for j := range count {
		if r.zmm[msk][j*n+n-1]&0x80 != 0 {
			va := at + uint64(signed(lane(index[j*w:], w), w))*uint64(mem.Scale)
			if i.AddrSize == 32 {
				va = uint64(uint32(va))
			}
			va += segment
			var e [8]byte
			if !c.transfer(va, e[:n], false) {
				return true
			}
			copy(r.zmm[dst][j*n:], e[:n])
		}
		clear(r.zmm[msk][j*n : j*n+n])
	}
	clear(r.zmm[msk][count*n:])
	clear(r.zmm[dst][count*n:])
	return true
}

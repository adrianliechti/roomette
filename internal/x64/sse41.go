package x64

import (
	"math"

	x "golang.org/x/arch/x86/x86asm"
)

// dot is DPPS (n 4) or DPPD (n 8) in each lane of 16 bytes of d and s,
// into d, and reports whether no exception stopped it. Each product and
// each sum is an operation of its own, which rounds as MXCSR says and has
// exceptions of its own, also for a product that is a denormal operand of
// a sum. The products that imm leaves out are +0. The lanes go step by
// step together: the products, the sums of two, their sum. An exception
// that is not masked stops the instruction after the step that has it.
// What a step flags then differs on AMD's processors: SSE's DPPS and DPPD
// flag only exceptions found before the operations computed, if there is
// one such, as other instructions do; VEX's flag every exception.
func (c *CPU) dot(n int, d, s []byte, imm byte, vex bool) bool {
	mul, add := x.MULPS, x.ADDPS
	if n == 8 {
		mul, add = x.MULPD, x.ADDPD
	}
	flag := c.raise
	if vex {
		flag = c.flag
	}
	var t vec
	lanes := len(d) / 16
	var status uint32
	for l := 0; l < 16*lanes; l += 16 {
		for j := 0; j < 16; j += n {
			if imm&(0x10<<(j/n)) != 0 {
				copy(t[l+j:l+j+n], d[l+j:])
				status |= c.arithmetic(mul, t[l+j:], s[l+j:], n)
			}
		}
	}
	if flag(status) {
		return false
	}
	status = 0
	for l := 0; l < 16*lanes; l += 16 {
		status |= c.arithmetic(add, t[l:], t[l+n:], n)
		if n == 4 {
			status |= c.arithmetic(add, t[l+8:], t[l+12:], n)
		}
	}
	if flag(status) {
		return false
	}
	if n == 4 {
		status = 0
		for l := 0; l < 16*lanes; l += 16 {
			status |= c.arithmetic(add, t[l:], t[l+8:], n)
		}
		if flag(status) {
			return false
		}
	}
	clear(d)
	for l := 0; l < 16*lanes; l += 16 {
		for j := 0; j < 16/n; j++ {
			if imm&(1<<j) != 0 {
				copy(d[l+j*n:], t[l:l+n])
			}
		}
	}
	return true
}

func (c *CPU) sse41() bool {
	i := c.inst
	a, b := i.Args[0], i.Args[1]
	imm := int(byte(c.read(i.Args[2], 1)))
	switch i.Op {
	case x.EXTRACTPS, x.PEXTRB, x.PEXTRD, x.PEXTRQ:
		n := 4
		if i.Op == x.PEXTRB {
			n = 1
		} else if i.Op == x.PEXTRQ {
			n = 8
		}
		s, _ := c.getVector(b, 16)
		c.write(a, n, lane(s[(imm&(16/n-1))*n:], n))
		return true
	case x.PINSRB, x.PINSRD, x.PINSRQ:
		n := 4
		if i.Op == x.PINSRB {
			n = 1
		} else if i.Op == x.PINSRQ {
			n = 8
		}
		d, _ := c.getVector(a, 16)
		setLane(d[(imm&(16/n-1))*n:], n, c.read(b, n))
		return c.putVector(a, d, 16)
	case x.PMOVSXBW, x.PMOVSXBD, x.PMOVSXBQ, x.PMOVSXWD, x.PMOVSXWQ, x.PMOVSXDQ,
		x.PMOVZXBW, x.PMOVZXBD, x.PMOVZXBQ, x.PMOVZXWD, x.PMOVZXWQ, x.PMOVZXDQ:
		return c.widen()
	}
	size := 16
	switch i.Op {
	case x.ROUNDSS:
		size = 4
	case x.ROUNDSD:
		size = 8
	case x.INSERTPS:
		if _, mem := b.(x.Mem); mem {
			size = 4
			imm &= 0x3f
		}
	}
	s, ok := c.alignedVector(b, size)
	if !ok {
		return false
	}
	d, _ := c.getVector(a, 16)
	switch i.Op {
	case x.MOVNTDQA:
		d = s
	case x.INSERTPS:
		dst, src := ((imm>>4)&3)*4, (imm>>6)*4
		copy(d[dst:dst+4], s[src:])
		for j := range 4 {
			if imm&(1<<j) != 0 {
				clear(d[j*4 : j*4+4])
			}
		}
	case x.PTEST:
		var intersection, difference byte
		for j := range d {
			intersection |= d[j] & s[j]
			difference |= ^d[j] & s[j]
		}
		c.r.flags = c.r.flags&^ArithmeticFlags | flag(intersection == 0, ZF) | flag(difference == 0, CF)
		return true
	case x.PHMINPOSUW:
		best, pos := le.Uint16(s[:]), 0
		for j := 1; j < 8; j++ {
			if v := le.Uint16(s[2*j:]); v < best {
				best, pos = v, j
			}
		}
		d = vector{}
		le.PutUint16(d[:], best)
		le.PutUint16(d[2:], uint16(pos))
	case x.BLENDPD, x.BLENDPS, x.PBLENDW, x.BLENDVPD, x.BLENDVPS, x.PBLENDVB:
		n := 4
		switch i.Op {
		case x.PBLENDVB:
			n = 1
		case x.PBLENDW:
			n = 2
		case x.BLENDPD, x.BLENDVPD:
			n = 8
		}
		for j := 0; j < 16; j += n {
			take := imm&(1<<(j/n)) != 0
			switch i.Op {
			case x.BLENDVPD, x.BLENDVPS, x.PBLENDVB:
				take = c.r.zmm[0][j+n-1]&0x80 != 0
			}
			if take {
				copy(d[j:j+n], s[j:j+n])
			}
		}
	case x.PACKUSDW:
		var out vector
		for j := range 8 {
			from := d
			if j >= 4 {
				from = s
			}
			v := int32(le.Uint32(from[(j&3)*4:]))
			le.PutUint16(out[j*2:], uint16(min(65535, max(0, v))))
		}
		d = out
	case x.MPSADBW:
		var out vector
		srcOff, dstOff := (imm&3)*4, imm&4
		for j := range 8 {
			sum := 0
			for k := range 4 {
				l, r := int(d[dstOff+j+k]), int(s[srcOff+k])
				sum += max(l, r) - min(l, r)
			}
			le.PutUint16(out[j*2:], uint16(sum))
		}
		d = out
	case x.PMULDQ:
		for j := 0; j < 16; j += 8 {
			v := signed(lane(d[j:], 4), 4) * signed(lane(s[j:], 4), 4)
			le.PutUint64(d[j:], uint64(v))
		}
	case x.DPPD, x.DPPS:
		n := 4
		if i.Op == x.DPPD {
			n = 8
		}
		if !c.dot(n, d[:], s[:], byte(imm), false) {
			return true
		}
	case x.ROUNDPD, x.ROUNDPS, x.ROUNDSD, x.ROUNDSS:
		n := 4
		if i.Op == x.ROUNDPD || i.Op == x.ROUNDSD {
			n = 8
		}
		mode := uint32(imm) & 3
		if imm&4 != 0 {
			mode = (c.r.mxcsr >> 13) & 3
		}
		var status uint32
		for j := 0; j < size; j += n {
			raw := lane(s[j:], n)
			expMask, quiet := uint64(0x7f800000), uint64(1<<22)
			if n == 8 {
				expMask, quiet = 0x7ff0000000000000, 1<<51
			}
			if raw&expMask == expMask && raw&(2*quiet-1) != 0 {
				if raw&quiet == 0 {
					status |= invalidFlag
				}
				setLane(d[j:], n, raw|quiet)
				continue
			}
			// A denormal operand is no exception to ROUND, and
			// imm says whether an inexact result is.
			f := floating(s[j:], n)
			if c.r.mxcsr&mxcsrDAZ != 0 && raw&expMask == 0 {
				f = math.Copysign(0, f)
			}
			v := roundMode(f, mode)
			if v != f && imm&8 == 0 {
				status |= precisionFlag
			}
			setFloat(d[j:], n, v)
		}
		if c.raise(status) {
			return true
		}
	default: // packed min/max, equality, greater-than and low multiply
		n := 4
		switch i.Op {
		case x.PMAXSB, x.PMINSB:
			n = 1
		case x.PMAXUW, x.PMINUW:
			n = 2
		case x.PCMPEQQ, x.PCMPGTQ:
			n = 8
		}
		for j := 0; j < 16; j += n {
			l, r := lane(d[j:], n), lane(s[j:], n)
			var z uint64
			switch i.Op {
			case x.PMAXSB, x.PMAXSD:
				z = uint64(max(signed(l, n), signed(r, n)))
			case x.PMINSB, x.PMINSD:
				z = uint64(min(signed(l, n), signed(r, n)))
			case x.PMAXUW, x.PMAXUD:
				z = max(l, r)
			case x.PMINUW, x.PMINUD:
				z = min(l, r)
			case x.PMULLD:
				z = l * r
			case x.PCMPEQQ:
				z = flag(l == r, Mask(n))
			case x.PCMPGTQ:
				z = flag(int64(l) > int64(r), Mask(n))
			}
			setLane(d[j:], n, z)
		}
	}
	return c.putVector(a, d, 16)
}

func (c *CPU) widen() bool {
	i := c.inst
	src, dst := 1, 2
	switch i.Op {
	case x.PMOVSXBD, x.PMOVZXBD:
		dst = 4
	case x.PMOVSXBQ, x.PMOVZXBQ:
		dst = 8
	case x.PMOVSXWD, x.PMOVZXWD:
		src, dst = 2, 4
	case x.PMOVSXWQ, x.PMOVZXWQ:
		src, dst = 2, 8
	case x.PMOVSXDQ, x.PMOVZXDQ:
		src, dst = 4, 8
	}
	v, ok := c.getVector(i.Args[1], 16/dst*src)
	if !ok {
		return false
	}
	var out vector
	for j := 0; j < 16/dst; j++ {
		z := lane(v[j*src:], src)
		switch i.Op {
		case x.PMOVSXBW, x.PMOVSXBD, x.PMOVSXBQ, x.PMOVSXWD, x.PMOVSXWQ, x.PMOVSXDQ:
			z = uint64(signed(z, src))
		}
		setLane(out[j*dst:], dst, z)
	}
	return c.putVector(i.Args[0], out, 16)
}

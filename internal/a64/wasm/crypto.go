package wasm

import (
	"github.com/adrianliechti/roomette/internal/a64"
	w "github.com/adrianliechti/roomette/internal/wasm"
)

// AES and the AdvSIMD loads and stores of structures of one element, for
// the translator to WebAssembly. Go's maps hash with AESE and AESMC, and
// load what they hash with LD1.

// aes translates AESE, AESD, AESMC and AESIMC (exec_crypto.go).
func (t *wtr) aes(inst uint32) bool {
	c := &t.C
	if t.isa&a64.IsaAES == 0 || inst>>22&3 != 0 {
		return false
	}
	d, n := a64.Rd(inst), a64.Rn(inst)
	v, r := t.Local(w.V128), t.Local(w.V128)
	vreg := func(k uint32) { c.LocalGet(lRegs); c.V128Load(0, vOff(k)) }
	switch op := inst >> 12 & 31; op {
	case 4, 5: // AESE, AESD: AddRoundKey, (Inv)ShiftRows, (Inv)SubBytes
		vreg(d)
		vreg(n)
		c.SIMD(w.V128Xor)
		c.LocalTee(v)
		c.LocalGet(v)
		var lanes [16]byte
		for col := range 4 {
			for row := range 4 {
				if op == 4 {
					lanes[4*col+row] = byte(4*((col+row)%4) + row)
				} else {
					lanes[4*col+row] = byte(4*((col-row+4)%4) + row)
				}
			}
		}
		c.Shuffle(lanes)
		c.LocalTee(v)
		c.LocalSet(r)
		box := uint32(w.DataAt)
		if op == 5 {
			box += 256
		}
		for k := range byte(16) {
			c.LocalGet(r)
			c.LocalGet(v)
			c.SIMDLane(w.I8x16Extract, k)
			c.Mem(w.I32Load8U, 1, 0, box)
			c.SIMDLane(w.I8x16Replace, k)
			c.LocalSet(r)
		}
	case 6, 7: // AESMC, AESIMC
		coef := [4]byte{2, 3, 1, 1}
		if op == 7 {
			coef = [4]byte{14, 11, 13, 9}
		}
		vreg(n)
		c.LocalSet(v)
		t.mixColumns(v, r, coef)
	default:
		return false
	}
	c.LocalGet(lRegs)
	c.LocalGet(r)
	c.V128Store(0, vOff(d))
	return true
}

// mixColumns leaves in r what mixColumns makes of v with coefficients coef:
// each byte of a column is the sum of coef[j] times the byte j rows below
// it, which is coef[j] times v with its columns' bytes rotated by j.
func (t *wtr) mixColumns(v, r uint32, coef [4]byte) {
	c := &t.C
	// v times 2, 4 and 8 in GF(2^8).
	var x [4]uint32 // x[k] is v times 2^k
	x[0] = v
	var poly, zero [16]byte
	for k := range poly {
		poly[k] = 0x1b
	}
	for k := 1; k < 4; k++ {
		x[k] = t.Local(w.V128)
		c.LocalGet(x[k-1])
		c.I32Const(1)
		c.SIMD(w.I8x16Shl)
		c.LocalGet(x[k-1])
		c.V128Const(zero)
		c.SIMD(w.I8x16LtS)
		c.V128Const(poly)
		c.SIMD(w.V128And)
		c.SIMD(w.V128Xor)
		c.LocalSet(x[k])
	}
	c.V128Const(zero)
	c.LocalSet(r)
	for j, m := range coef {
		// m times v, then rotated by j.
		first := true
		for k := range 4 {
			if m>>k&1 == 0 {
				continue
			}
			c.LocalGet(x[k])
			if !first {
				c.SIMD(w.V128Xor)
			}
			first = false
		}
		if j != 0 {
			tmp := t.Local(w.V128)
			c.LocalTee(tmp)
			c.LocalGet(tmp)
			var lanes [16]byte
			for col := range 4 {
				for row := range 4 {
					lanes[4*col+row] = byte(4*col + (row+j)%4)
				}
			}
			c.Shuffle(lanes)
		}
		c.LocalGet(r)
		c.SIMD(w.V128Xor)
		c.LocalSet(r)
	}
}

// structures translates LD1 and ST1 of one to four registers, whose
// elements are not interleaved (exec_mem.go's structures).
func (t *wtr) structures(inst uint32) bool {
	c := &t.C
	q, load, size := inst>>30&1, inst>>22&1 != 0, inst>>10&3
	var rpt, selem int
	switch inst >> 12 & 15 {
	case 0:
		rpt, selem = 1, 4
	case 2:
		rpt, selem = 4, 1
	case 4:
		rpt, selem = 1, 3
	case 6:
		rpt, selem = 3, 1
	case 7:
		rpt, selem = 1, 1
	case 8:
		rpt, selem = 1, 2
	case 10:
		rpt, selem = 2, 1
	default:
		return false
	}
	if size == 3 && q == 0 && selem != 1 {
		return false
	}
	regBytes := 8 << q
	total := rpt * selem * regBytes
	reg := func(k int) uint32 { return (a64.Rd(inst) + uint32(k)) % 32 }
	if selem > 1 {
		return t.structAccess(inst, total, load, func(a where) { t.interleaved(a, reg, selem, 1<<size, q, load) })
	}
	return t.structAccess(inst, total, load, func(a where) {
		for r := range rpt {
			v := vOff(reg(r))
			at := uint32(r * regBytes)
			for half := uint32(0); half < uint32(regBytes); half += 8 {
				if load {
					c.LocalGet(lRegs)
					a.push(c)
					a.mem(c, w.I64Load, 0, at+half)
					c.Mem(w.I64Store, 0, 3, v+half)
				} else {
					a.push(c)
					c.LocalGet(lRegs)
					c.Mem(w.I64Load, 0, 3, v+half)
					a.mem(c, w.I64Store, 0, at+half)
				}
			}
			if load && q == 0 {
				c.LocalGet(lRegs)
				c.I64Const(0)
				c.Mem(w.I64Store, 0, 3, v+8)
			}
		}
	})
}

// interleaved moves the structures of selem elements of eb bytes between
// memory at a and the registers reg(0) to reg(selem-1), 8<<q bytes each:
// element e of register k is at (e*selem + k)*eb. Memory is in chunks of 16
// bytes, the last perhaps of 8, and a register or a chunk is made of the
// others with a shuffle of each one it takes bytes from.
func (t *wtr) interleaved(a where, reg func(int) uint32, selem, eb int, q uint32, load bool) {
	c := &t.C
	regBytes := 8 << q
	total := selem * regBytes
	chunks := (total + 15) / 16
	// gather makes from the inputs, which push, the 16 bytes whose sources
	// src gives: an input and its byte, or -1 for a byte not wanted.
	gather := func(ins []func(), src func(j int) (int, int)) {
		var from [16][2]int
		for j := range from {
			from[j][0], from[j][1] = src(j)
		}
		first := true
		for in := range ins {
			used := false
			for j := range from {
				used = used || from[j][0] == in
			}
			if !used {
				continue
			}
			var lanes [16]byte
			if first {
				// The first two inputs that it takes from, or one twice.
				next := in
				for n := in + 1; n < len(ins); n++ {
					for j := range from {
						if from[j][0] == n && next == in {
							next = n
						}
					}
				}
				for j := range lanes {
					switch from[j][0] {
					case in:
						lanes[j] = byte(from[j][1])
					case next:
						lanes[j] = byte(16 + from[j][1])
					}
				}
				ins[in]()
				ins[next]()
				c.Shuffle(lanes)
				first = false
				for j := range from {
					if from[j][0] == next {
						from[j][0] = -2 // done
					}
				}
				continue
			}
			for j := range lanes {
				lanes[j] = byte(j)
				if from[j][0] == in {
					lanes[j] = byte(16 + from[j][1])
				}
			}
			ins[in]()
			c.Shuffle(lanes)
		}
		if first {
			c.V128Const([16]byte{})
		}
	}
	if load {
		var ins []func()
		for k := range chunks {
			l := t.TmpV(4 + k)
			a.push(c)
			if 16*(k+1) <= total {
				a.simd(c, v128Load, 0, uint32(16*k))
			} else {
				a.mem(c, w.I64Load, 0, uint32(16*k))
				c.SIMD(0x12) // i64x2.splat
			}
			c.LocalSet(l)
			ins = append(ins, func() { c.LocalGet(l) })
		}
		for k := range selem {
			gather(ins, func(j int) (int, int) {
				if j >= regBytes {
					return -1, 0
				}
				at := (j/eb*selem+k)*eb + j%eb
				return at / 16, at % 16
			})
			t.vput(reg(k), q)
		}
		return
	}
	var ins []func()
	for k := range selem {
		r := reg(k)
		ins = append(ins, func() { t.vget(r) })
	}
	for ch := range chunks {
		gather(ins, func(j int) (int, int) {
			at := 16*ch + j
			if at >= total {
				return -1, 0
			}
			unit := at / eb
			return unit % selem, unit/selem*eb + at%eb
		})
		l := t.TmpV(4)
		c.LocalSet(l)
		a.push(c)
		c.LocalGet(l)
		if 16*(ch+1) <= total {
			a.simd(c, v128Store, 0, uint32(16*ch))
		} else {
			c.SIMDLane(0x1d, 0) // i64x2.extract_lane
			a.mem(c, w.I64Store, 0, uint32(16*ch))
		}
	}
}

// structure translates LD1 to LD4 and ST1 to ST4 of one element, and LD1R
// to LD4R (exec_mem.go's structure).
func (t *wtr) structure(inst uint32) bool {
	c := &t.C
	q, load, size, sbit := inst>>30&1, inst>>22&1 != 0, inst>>10&3, inst>>12&1
	selem := int(inst>>13&1<<1|inst>>21&1) + 1
	scale := inst >> 14 & 3
	var index uint32
	replicate := false
	switch scale {
	case 0:
		index = q<<3 | sbit<<2 | size
	case 1:
		if size&1 != 0 {
			return false
		}
		index = q<<2 | sbit<<1 | size>>1
	case 2:
		switch {
		case size&2 != 0:
			return false
		case size == 0:
			index = q<<1 | sbit
		case sbit == 0:
			scale, index = 3, q
		default:
			return false
		}
	case 3:
		if !load || sbit != 0 {
			return false
		}
		scale, replicate = size, true
	}
	ebytes := 1 << scale
	return t.structAccess(inst, selem*ebytes, load, func(a where) {
		for k := range selem {
			r := (a64.Rd(inst) + uint32(k)) % 32
			v := vOff(r)
			at := uint32(k * ebytes)
			switch {
			case replicate:
				a.push(c)
				a.mem(c, loadOp(ebytes, extZero), 0, at)
				t.splat(scale)
				c.LocalSet(t.t0)
				t.putV(r, q, func() { c.LocalGet(t.t0) }, func() { c.LocalGet(t.t0) })
			case load:
				c.LocalGet(lRegs)
				a.push(c)
				a.mem(c, loadOp(ebytes, extZero), 0, at)
				c.Mem(storeOp(ebytes), 0, 0, v+index*uint32(ebytes))
			default:
				a.push(c)
				c.LocalGet(lRegs)
				c.Mem(loadOp(ebytes, extZero), 0, 0, v+index*uint32(ebytes))
				a.mem(c, storeOp(ebytes), 0, at)
			}
		}
	})
}

// structAccess makes the access of the total bytes at the base register
// of a load or store of structures, which move moves (access), and adds to
// the base after, if the instruction says.
func (t *wtr) structAccess(inst uint32, total int, load bool, move func(where)) bool {
	c := &t.C
	post := inst>>23&1 != 0
	if !post && inst>>16&31 != 0 {
		return false
	}
	n := a64.Rn(inst)
	t.gsp(n)
	c.LocalTee(t.base)
	c.LocalSet(t.va)
	t.access(total, !load, true, move)
	if post {
		c.LocalGet(t.base)
		if m := a64.Rm(inst); m != 31 {
			t.gx(m)
		} else {
			c.I64Const(int64(total))
		}
		c.Op(w.I64Add)
		t.ssp(n)
	}
	return true
}

// words loads the four 32-bit words of Vk into i32 scratch locals.
func (t *wtr) words(k uint32) (l [4]uint32) {
	c := &t.C
	for j := range l {
		l[j] = t.TmpI32()
		c.LocalGet(lRegs)
		c.Mem(w.I32Load, 0, 2, vOff(k)+4*uint32(j))
		c.LocalSet(l[j])
	}
	return l
}

// sha translates the SHA1 and SHA256 instructions of three registers
// (sha3Reg) and of two (sha2Reg), with the words of the registers in i32
// locals: each word a round makes is a new local, and the rotation of the
// state from round to round only renames them.
func (t *wtr) sha(inst uint32) bool {
	c := &t.C
	three := inst&0xff208c00 == 0x5e000000
	op := inst >> 12 & 31
	if three {
		op &= 7
	}
	sha1 := op <= 3 && three || op <= 1 && !three
	switch {
	case inst>>22&3 != 0, three && op == 7, !three && op > 2:
		return false
	case sha1 && t.isa&a64.IsaSHA1 == 0, !sha1 && t.isa&a64.IsaSHA2 == 0:
		return false
	}
	t.ResetI32()
	d := a64.Rd(inst)
	x, y := t.words(d), t.words(a64.Rn(inst))
	var m [4]uint32
	if three {
		m = t.words(a64.Rm(inst))
	}
	get := c.LocalGet
	op2 := func(op byte) { c.Op(op) }
	rot := func(l uint32, n int32, right bool) {
		get(l)
		c.I32Const(n)
		if right {
			op2(w.I32Rotr)
		} else {
			op2(w.I32Rotl)
		}
	}
	// sigma is l rotated right by a, by b, and rotated (or shifted) by k,
	// exclusive-ored.
	sigma := func(l uint32, a, b, k int32, shift bool) {
		rot(l, a, true)
		rot(l, b, true)
		op2(w.I32Xor)
		if shift {
			get(l)
			c.I32Const(k)
			op2(w.I32ShrU)
		} else {
			rot(l, k, true)
		}
		op2(w.I32Xor)
	}
	choose := func(a, b, d uint32) {
		get(b)
		get(d)
		op2(w.I32Xor)
		get(a)
		op2(w.I32And)
		get(d)
		op2(w.I32Xor)
	}
	majority := func(a, b, d uint32) {
		get(a)
		get(b)
		op2(w.I32And)
		get(a)
		get(b)
		op2(w.I32Or)
		get(d)
		op2(w.I32And)
		op2(w.I32Or)
	}
	parity := func(a, b, d uint32) { get(a); get(b); op2(w.I32Xor); get(d); op2(w.I32Xor) }
	set := func() uint32 { l := t.TmpI32(); c.LocalSet(l); return l }
	switch {
	case three && op <= 2: // SHA1C, SHA1P, SHA1M
		f := [3]func(a, b, d uint32){choose, parity, majority}[op]
		e := y[0]
		for k := range 4 {
			get(e)
			rot(x[0], 5, false)
			op2(w.I32Add)
			f(x[1], x[2], x[3])
			op2(w.I32Add)
			get(m[k])
			op2(w.I32Add)
			ne := set()
			rot(x[1], 30, false)
			x1 := set()
			x, e = [4]uint32{ne, x[0], x1, x[2]}, x[3]
		}
	case three && op == 3: // SHA1SU0
		src := [4][3]uint32{{x[2], x[0], m[0]}, {x[3], x[1], m[1]}, {y[0], x[2], m[2]}, {y[1], x[3], m[3]}}
		for k, s := range src {
			parity(s[0], s[1], s[2])
			x[k] = set()
		}
	case three && op <= 5: // SHA256H, SHA256H2
		if op == 5 {
			x, y = y, x
		}
		for k := range 4 {
			get(y[3])
			sigma(y[0], 6, 11, 25, false)
			op2(w.I32Add)
			choose(y[0], y[1], y[2])
			op2(w.I32Add)
			get(m[k])
			op2(w.I32Add)
			tt := set()
			get(x[3])
			get(tt)
			op2(w.I32Add)
			x3 := set()
			get(tt)
			sigma(x[0], 2, 13, 22, false)
			op2(w.I32Add)
			majority(x[0], x[1], x[2])
			op2(w.I32Add)
			y3 := set()
			x, y = [4]uint32{y3, x[0], x[1], x[2]}, [4]uint32{x3, y[0], y[1], y[2]}
		}
		if op == 5 {
			x = y
		}
	case three: // SHA256SU1
		t0 := [4]uint32{y[1], y[2], y[3], m[0]}
		var r [4]uint32
		for k := range 4 {
			e := m[k%2+2]
			if k >= 2 {
				e = r[k-2]
			}
			sigma(e, 17, 19, 10, true)
			get(x[k])
			op2(w.I32Add)
			get(t0[k])
			op2(w.I32Add)
			r[k] = set()
		}
		x = r
	case op == 0: // SHA1H
		rot(y[0], 30, false)
		x[0] = set()
		c.I32Const(0)
		x[1] = set()
		x[2], x[3] = x[1], x[1]
	case op == 1: // SHA1SU1
		tt := [4]uint32{}
		for k := range 3 {
			get(x[k])
			get(y[k+1])
			op2(w.I32Xor)
			tt[k] = set()
		}
		tt[3] = x[3]
		for k := range 4 {
			rot(tt[k], 1, false)
			if k == 3 {
				rot(tt[0], 2, false)
				op2(w.I32Xor)
			}
			x[k] = set()
		}
	default: // SHA256SU0
		tt := [4]uint32{x[1], x[2], x[3], y[0]}
		var r [4]uint32
		for k := range 4 {
			get(x[k])
			sigma(tt[k], 7, 18, 3, true)
			op2(w.I32Add)
			r[k] = set()
		}
		x = r
	}
	for j, l := range x {
		c.LocalGet(lRegs)
		c.LocalGet(l)
		c.Mem(w.I32Store, 0, 2, vOff(d)+4*uint32(j))
	}
	return true
}

// cryptoWide translates SHA512H, SHA512H2, SHA512SU0, SHA512SU1, RAX1,
// EOR3, BCAX and XAR (cryptoWide), the SHA512 ones on the 64-bit halves in
// i64 locals.
func (t *wtr) cryptoWide(inst uint32) bool {
	c := &t.C
	d, n, m := a64.Rd(inst), a64.Rn(inst), a64.Rm(inst)
	sha512, sha3 := t.isa&a64.IsaSHA512 != 0, t.isa&a64.IsaSHA3 != 0
	switch {
	case inst&0xff808000 == 0xce000000: // EOR3, BCAX
		if !sha3 || inst>>21&3 > 1 {
			return false
		}
		t.vget(n)
		t.vget(m)
		if inst>>21&3 == 1 {
			t.vget(a64.Ra(inst))
			c.SIMD(w.V128AndNot)
		} else {
			c.SIMD(w.V128Xor)
			t.vget(a64.Ra(inst))
		}
		c.SIMD(w.V128Xor)
		t.vput(d, 1)
		return true
	case inst&0xffe00000 == 0xce800000: // XAR
		if !sha3 {
			return false
		}
		k := int32(inst >> 10 & 63)
		x := t.TmpV(0)
		t.vget(n)
		t.vget(m)
		c.SIMD(w.V128Xor)
		c.LocalTee(x)
		c.I32Const(k)
		c.SIMD(w.VShrU[3])
		c.LocalGet(x)
		c.I32Const(64 - k)
		c.SIMD(w.VShl[3])
		c.SIMD(w.V128Or)
		t.vput(d, 1)
		return true
	}
	var op uint32
	switch {
	case inst&0xffe0f000 == 0xce608000:
		op = inst >> 10 & 3
		if op < 3 && !sha512 || op == 3 && !sha3 {
			return false
		}
	case inst&0xfffff000 == 0xcec08000:
		if !sha512 || inst>>10&3 != 0 {
			return false
		}
		op = 4 // SHA512SU0
	default:
		return false
	}
	x0, x1, y0, y1 := t.t0, t.t1, t.t2, t.t3
	w0, w1 := t.Local(w.I64), t.Local(w.I64)
	for k, l := range [6]uint32{x0, x1, y0, y1, w0, w1} {
		t.vHalf([3]uint32{n, m, d}[k/2], uint32(k%2))
		c.LocalSet(l)
	}
	ror := func(l uint32, k int64) {
		c.LocalGet(l)
		c.I64Const(k)
		c.Op(w.I64Rotr)
	}
	shr := func(l uint32, k int64) {
		c.LocalGet(l)
		c.I64Const(k)
		c.Op(w.I64ShrU)
	}
	sigma := func(l uint32, a, b, k int64, shift bool) {
		ror(l, a)
		ror(l, b)
		c.Op(w.I64Xor)
		if shift {
			shr(l, k)
		} else {
			ror(l, k)
		}
		c.Op(w.I64Xor)
	}
	and3 := func(a, b, k uint32) { // a&b ^ a&k ^ b&k
		c.LocalGet(a)
		c.LocalGet(b)
		c.Op(w.I64And)
		c.LocalGet(a)
		c.LocalGet(k)
		c.Op(w.I64And, w.I64Xor)
		c.LocalGet(b)
		c.LocalGet(k)
		c.Op(w.I64And, w.I64Xor)
	}
	choose := func(a, b, k uint32) { // a&b ^ ^a&k
		c.LocalGet(a)
		c.LocalGet(b)
		c.Op(w.I64And)
		c.LocalGet(a)
		c.I64Const(-1)
		c.Op(w.I64Xor)
		c.LocalGet(k)
		c.Op(w.I64And, w.I64Xor)
	}
	lo, hi := t.va, t.base
	switch op {
	case 0: // SHA512H
		choose(y1, x0, x1)
		sigma(y1, 14, 18, 41, false)
		c.Op(w.I64Add)
		c.LocalGet(w1)
		c.Op(w.I64Add)
		c.LocalTee(hi)
		c.LocalGet(y0)
		c.Op(w.I64Add)
		c.LocalSet(lo) // t
		choose(lo, y1, x0)
		sigma(lo, 14, 18, 41, false)
		c.Op(w.I64Add)
		c.LocalGet(w0)
		c.Op(w.I64Add)
		c.LocalSet(lo)
	case 1: // SHA512H2
		and3(x0, y1, y0)
		sigma(y0, 28, 34, 39, false)
		c.Op(w.I64Add)
		c.LocalGet(w1)
		c.Op(w.I64Add)
		c.LocalSet(hi)
		and3(hi, y0, y1)
		sigma(hi, 28, 34, 39, false)
		c.Op(w.I64Add)
		c.LocalGet(w0)
		c.Op(w.I64Add)
		c.LocalSet(lo)
	case 2: // SHA512SU1
		for k, l := range [2]uint32{lo, hi} {
			c.LocalGet([2]uint32{w0, w1}[k])
			sigma([2]uint32{x0, x1}[k], 19, 61, 6, true)
			c.Op(w.I64Add)
			c.LocalGet([2]uint32{y0, y1}[k])
			c.Op(w.I64Add)
			c.LocalSet(l)
		}
	case 3: // RAX1
		for k, l := range [2]uint32{lo, hi} {
			c.LocalGet([2]uint32{x0, x1}[k])
			c.LocalGet([2]uint32{y0, y1}[k])
			c.I64Const(1)
			c.Op(w.I64Rotl, w.I64Xor)
			c.LocalSet(l)
		}
	default: // SHA512SU0
		c.LocalGet(w1)
		sigma(x0, 1, 8, 7, true)
		c.Op(w.I64Add)
		c.LocalSet(hi)
		c.LocalGet(w0)
		sigma(w1, 1, 8, 7, true)
		c.Op(w.I64Add)
		c.LocalSet(lo)
	}
	t.putV(d, 1, func() { c.LocalGet(lo) }, func() { c.LocalGet(hi) })
	return true
}

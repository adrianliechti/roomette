package x64

import (
	"math/bits"

	x "golang.org/x/arch/x86/x86asm"
)

// XSAVE and its kin save and restore the state components that XCR0
// enables: x87 (0), SSE (1), the upper halves of the YMM registers (2), and
// with AVX-512 the opmask registers (5), the upper halves of ZMM0 to ZMM15
// (6) and ZMM16 to ZMM31 (7). The kernel sets XCR0 in the register frame:
// 0xe7 with AVX-512, 7 with AVX, 3 without.
//
// What these instructions do where the manuals leave a choice is what an
// AMD EPYC (Zen 4) does: XSAVE writes every requested component and flags
// the ones in use; XSAVEOPT does not write a component in its initial
// state, but writes MXCSR; XSAVEC takes SSE to be in use while MXCSR is
// not 1F80H; and a component is in use exactly when it differs from its
// initial state.
const (
	xsaveHeader = 512 // XSTATE_BV, XCOMP_BV and 48 reserved bytes
	xsaveLegacy = 576 // the legacy region and the header
	xsaveSize   = 0xa80
)

// xcomponents are the components after the header: where the standard form
// has each, and its size. The compacted form has them in this order right
// after the header, without the gaps.
var xcomponents = [8]struct{ offset, size int }{
	2: {xsaveLegacy, 256},
	5: {0x440, 64},
	6: {0x480, 512},
	7: {0x680, 1024},
}

// xextended is the components that xcomponents has.
const xextended = 1<<2 | 1<<5 | 1<<6 | 1<<7

// xsaveFeatures is what XCR0 may enable, and what the area of XSAVE has
// room for.
func (c *CPU) xsaveFeatures() uint64 {
	switch {
	case c.isa&isaAVX512F != 0:
		return 0xe7
	case c.isa&isaAVX != 0:
		return 7
	}
	return 3
}

// standardSize is the bytes of the standard form that the components of
// mask take, and compactedSize those of the compacted form.
func standardSize(mask uint64) int {
	n := xsaveLegacy
	for k, x := range xcomponents {
		if mask&xextended&(1<<k) != 0 {
			n = max(n, x.offset+x.size)
		}
	}
	return n
}

func compactedSize(mask uint64) int {
	n := xsaveLegacy
	for k, x := range xcomponents {
		if mask&xextended&(1<<k) != 0 {
			n += x.size
		}
	}
	return n
}

// compactedOffset is where the compacted form whose XCOMP_BV is comp has
// component k.
func compactedOffset(comp uint64, k int) int {
	return compactedSize(comp & (1<<k - 1))
}

// xsaveLeaf is leaf 0xD of CPUID.
func (c *CPU) xsaveLeaf(sub uint32) (a, b, cx, d uint32) {
	if c.isa&isaXSAVE == 0 {
		return
	}
	features := c.xsaveFeatures()
	enabled := c.r.xcr0 & features
	switch sub {
	case 0:
		a, b, cx = uint32(features), uint32(standardSize(enabled)), uint32(standardSize(features))
	case 1:
		a = uint32(flag(c.isa&isaXSAVEOPT != 0, 1) | flag(c.isa&isaXSAVEC != 0, 2))
		if c.isa&isaXSAVEC != 0 {
			b = uint32(compactedSize(enabled))
		}
	default:
		if sub < 8 && features&xextended&(1<<sub) != 0 {
			x := xcomponents[sub]
			a, b = uint32(x.size), uint32(x.offset)
		}
	}
	return
}

// xinuse is the state components that are not in their initial state.
func (c *CPU) xinuse() uint64 {
	r := c.r
	var used uint64
	if r.fpuCW != 0x37f || r.fpuSW != 0 || r.fpuTW != 0xffff || r.fpuOp != 0 || r.fpuIP != 0 || r.fpuDP != 0 {
		used |= 1
	}
	for i := range r.st {
		if le.Uint64(r.st[i][:]) != 0 || le.Uint16(r.st[i][8:]) != 0 {
			used |= 1
		}
	}
	zero := func(b []byte) bool {
		for _, v := range b {
			if v != 0 {
				return false
			}
		}
		return true
	}
	for i := range 16 {
		z := r.zmm[i][:]
		used |= flag(!zero(z[:16]), 2) | flag(!zero(z[16:32]), 4) | flag(!zero(z[32:]), 1<<6)
		used |= flag(!zero(r.zmm[16+i][:]), 1<<7)
	}
	for _, k := range r.k {
		used |= flag(k != 0, 1<<5)
	}
	return used
}

// xcopy copies xextended component k between the registers and b, which
// has its bytes: to b, or from it if load.
func (c *CPU) xcopy(k int, b []byte, load bool) {
	r := c.r
	move := func(reg, mem []byte) {
		if load {
			copy(reg, mem)
		} else {
			copy(mem, reg)
		}
	}
	for i := range 16 {
		switch k {
		case 2:
			move(r.zmm[i][16:32], b[16*i:])
		case 5:
			if i < 8 {
				if load {
					r.k[i] = le.Uint64(b[8*i:])
				} else {
					le.PutUint64(b[8*i:], r.k[i])
				}
			}
		case 6:
			move(r.zmm[i][32:], b[32*i:])
		case 7:
			move(r.zmm[16+i][:], b[64*i:])
		}
	}
}

// fxSave puts the x87 state, MXCSR and the XMM registers where FXSAVE and
// the legacy region of XSAVE have them. wide is the 64-bit form, with
// 64-bit instruction and data pointers.
func (c *CPU) fxSave(image []byte, wide, x87, mxcsr, sse bool) {
	r := c.r
	if x87 {
		le.PutUint16(image[:], r.fpuCW)
		le.PutUint16(image[2:], r.fpuSW)
		image[4], image[5] = 0, 0
		le.PutUint16(image[6:], r.fpuOp)
		if wide {
			le.PutUint64(image[8:], r.fpuIP)
			le.PutUint64(image[16:], r.fpuDP)
		} else {
			le.PutUint64(image[8:], uint64(uint32(r.fpuIP)))
			le.PutUint64(image[16:], uint64(uint32(r.fpuDP)))
		}
		for i := range 8 {
			if (r.fpuTW>>(2*i))&3 != 3 {
				image[4] |= 1 << i
			}
			physical := (int(r.fpuSW>>11) + i) & 7
			copy(image[32+16*i:32+16*i+10], r.st[physical][:10])
			clear(image[32+16*i+10 : 32+16*i+16])
		}
	}
	if mxcsr {
		le.PutUint32(image[24:], r.mxcsr)
		le.PutUint32(image[28:], 0xffff)
	}
	if sse {
		for i := range 16 {
			copy(image[160+16*i:], r.zmm[i][:16])
		}
	}
}

// fxLoad is the way back for the x87 state and the XMM registers; the
// caller loads MXCSR. The tags come from the registers that the image
// says are in use.
func (c *CPU) fxLoad(image []byte, wide, x87, sse bool) {
	r := c.r
	if x87 {
		r.fpuCW, r.fpuSW, r.fpuOp = le.Uint16(image[:]), le.Uint16(image[2:]), le.Uint16(image[6:])&0x7ff
		r.fpuIP, r.fpuDP = le.Uint64(image[8:]), le.Uint64(image[16:])
		if !wide {
			r.fpuIP = uint64(uint32(r.fpuIP))
			r.fpuDP = uint64(uint32(r.fpuDP))
		}
		r.fpuTW = 0xffff
		for i := range 8 {
			p := (int(r.fpuSW>>11) + i) & 7
			copy(r.st[p][:10], image[32+16*i:])
			if image[4]&(1<<p) == 0 {
				continue
			}
			sig, exp := le.Uint64(r.st[p][:]), le.Uint16(r.st[p][8:])&0x7fff
			tag := uint16(0)
			if exp == 0 && sig == 0 {
				tag = 1
			} else if exp == 0 || exp == 0x7fff || sig>>63 == 0 {
				tag = 2
			}
			r.fpuTW = r.fpuTW&^(3<<(2*p)) | tag<<(2*p)
		}
	}
	if sse {
		for i := range 16 {
			copy(r.zmm[i][:16], image[160+16*i:])
		}
	}
}

// xinit puts the components in mask in their initial state. MXCSR is the
// caller's.
func (c *CPU) xinit(mask uint64) {
	r := c.r
	if mask&1 != 0 {
		r.fpuCW, r.fpuSW, r.fpuTW, r.fpuOp, r.fpuIP, r.fpuDP = 0x37f, 0, 0xffff, 0, 0, 0
		r.st = [8][16]byte{}
	}
	if mask&2 != 0 {
		for i := range 16 {
			clear(r.zmm[i][:16])
		}
	}
	var zero [1024]byte
	for k := range xcomponents {
		if mask&xextended&(1<<k) != 0 {
			c.xcopy(k, zero[:], true)
		}
	}
}

// xarea gives the n bytes of guest memory at va as one or two slices, if
// all of them may be accessed so: a fault is taken before anything
// changes.
func (c *CPU) xarea(va uint64, n int, access uint32) (first, second []byte, ok bool) {
	p := c.page(va, access)
	if p == nil {
		return nil, nil, false
	}
	first = p[va&4095:]
	if len(first) >= n {
		return first[:n], nil, true
	}
	q := c.page(va+uint64(len(first)), access)
	if q == nil {
		return nil, nil, false
	}
	return first, q[:n-len(first)], true
}

// xstate runs XGETBV and the instructions that save and restore state
// components.
func (c *CPU) xstate() bool {
	i := c.inst
	if c.isa&isaXSAVE == 0 {
		return false
	}
	for _, p := range i.Prefix {
		if p == 0 {
			break
		}
		if p&x.PrefixIgnored == 0 && (byte(p) == 0x66 || byte(p) == 0xf2 || byte(p) == 0xf3 || byte(p) == 0xf0) {
			return false
		}
	}
	xcr0 := c.r.xcr0 & c.xsaveFeatures()
	if i.Op == x.XGETBV {
		if uint32(c.r.gpr[1]) != 0 {
			c.event, c.addr = gpf, c.r.rip
			return true
		}
		c.r.gpr[0], c.r.gpr[2] = uint64(uint32(xcr0)), xcr0>>32
		return true
	}
	switch i.Op {
	case x.XSAVEOPT, x.XSAVEOPT64:
		if c.isa&isaXSAVEOPT == 0 {
			return false
		}
	case x.XSAVEC, x.XSAVEC64:
		if c.isa&isaXSAVEC == 0 {
			return false
		}
	case x.XSAVE, x.XSAVE64, x.XRSTOR, x.XRSTOR64:
	default:
		return false
	}
	m, ok := i.Args[0].(x.Mem)
	if !ok {
		return false
	}
	va := c.address(m, true)
	if va&63 != 0 {
		c.event, c.addr = gpf, c.r.rip
		return true
	}
	rfbm := xcr0 & (c.r.gpr[2]<<32 | uint64(uint32(c.r.gpr[0])))
	wide := i.Op == x.XSAVE64 || i.Op == x.XSAVEOPT64 || i.Op == x.XSAVEC64 || i.Op == x.XRSTOR64
	restore := i.Op == x.XRSTOR || i.Op == x.XRSTOR64
	compacted := i.Op == x.XSAVEC || i.Op == x.XSAVEC64
	n := standardSize(rfbm)
	switch {
	case compacted:
		n = compactedSize(rfbm)
	case restore:
		// The header says which form the area has, and which of the
		// components it holds.
		head, rest, ok := c.xarea(va, xsaveLegacy, 0)
		if !ok {
			return true
		}
		var header [xsaveLegacy]byte
		copy(header[copy(header[:], head):], rest)
		bv, comp := le.Uint64(header[xsaveHeader:]), le.Uint64(header[xsaveHeader+8:])
		n = standardSize(rfbm & bv)
		if want := rfbm & bv & xextended; comp>>63 != 0 && want != 0 {
			// To the end of the last component that it restores.
			n = compactedSize(comp & (2<<(63-bits.LeadingZeros64(want)) - 1))
		}
	}
	access := uint32(1)
	if restore {
		access = 0
	}
	first, second, ok := c.xarea(va, n, access)
	if !ok {
		return true
	}
	area := first
	if second != nil {
		// The state helpers need one contiguous image. Keep the original
		// bytes for the components and header fields a save skips.
		var image [xsaveSize]byte
		area = image[:n]
		copy(area, first)
		copy(area[len(first):], second)
	}
	if restore {
		c.xrstor(area, rfbm, xcr0, wide)
		return true
	}
	used := c.xinuse()
	header := area[xsaveHeader:]
	if compacted {
		// Only components in use, in the order of their numbers after
		// the header.
		if c.r.mxcsr != 0x1f80 {
			used |= 2
		}
		save := rfbm & used
		c.fxSave(area, wide, save&1 != 0, save&2 != 0, save&2 != 0)
		le.PutUint64(header, save)
		le.PutUint64(header[8:], 1<<63|rfbm)
		for k, x := range xcomponents {
			if save&xextended&(1<<k) != 0 {
				at := compactedOffset(rfbm, k)
				c.xcopy(k, area[at:at+x.size], false)
			}
		}
	} else {
		save := rfbm
		if i.Op == x.XSAVEOPT || i.Op == x.XSAVEOPT64 {
			save &= used
		}
		c.fxSave(area, wide, save&1 != 0, rfbm&6 != 0, save&2 != 0)
		for k, x := range xcomponents {
			if save&xextended&(1<<k) != 0 {
				c.xcopy(k, area[x.offset:x.offset+x.size], false)
			}
		}
		le.PutUint64(header, le.Uint64(header)&^rfbm|used&rfbm)
	}
	if second != nil {
		copy(first, area)
		copy(second, area[len(first):])
	}
	return true
}

// xrstor restores the components in rfbm from the area, in the standard or
// the compacted form that its header says, after checking all of it.
func (c *CPU) xrstor(area []byte, rfbm, xcr0 uint64, wide bool) {
	header := area[xsaveHeader:]
	bv, comp := le.Uint64(header), le.Uint64(header[8:])
	mxcsr := le.Uint32(area[24:])
	compacted := comp>>63 != 0
	fail := func() { c.event, c.addr = gpf, c.r.rip }
	loadMXCSR := false
	if compacted {
		if c.isa&isaXSAVEC == 0 || comp&^(1<<63)&^xcr0 != 0 || bv&^comp != 0 {
			fail()
			return
		}
		for _, v := range header[16:64] {
			if v != 0 {
				fail()
				return
			}
		}
		loadMXCSR = rfbm&bv&2 != 0
	} else {
		if bv&^xcr0 != 0 || le.Uint64(header[8:]) != 0 || le.Uint64(header[16:]) != 0 {
			fail()
			return
		}
		loadMXCSR = rfbm&6 != 0
	}
	if loadMXCSR && mxcsr>>16 != 0 {
		fail()
		return
	}
	load := rfbm & bv
	c.xinit(rfbm &^ bv)
	c.fxLoad(area, wide, load&1 != 0, load&2 != 0)
	for k, x := range xcomponents {
		if load&xextended&(1<<k) == 0 {
			continue
		}
		at := x.offset
		if compacted {
			at = compactedOffset(comp, k)
		}
		c.xcopy(k, area[at:at+x.size], true)
	}
	switch {
	case loadMXCSR:
		c.r.mxcsr = mxcsr
	case compacted && rfbm&2 != 0:
		c.r.mxcsr = 0x1f80
	}
}

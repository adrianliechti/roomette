//go:build amd64 || arm64

package x64

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"hash/fnv"
	"io"
	"math/bits"
	"math/rand/v2"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"

	x "golang.org/x/arch/x86/x86asm"
)

// AVX-512 against a processor. evexCases makes one instruction of each form
// of evex.go, and of the VEX instructions of the opmask registers, after
// another, each with what its prefix may say chosen at random: the vector
// length, EVEX.W where it is ignored, an opmask or none, EVEX.z, EVEX.b
// with a broadcast or, with registers, a rounding, and registers 0 to 31.
// The state is random too: the vector registers have special numbers of
// either width, the opmask registers patterns, and MXCSR rounds every way,
// takes denormals for zeros and flushes them or not, and has exceptions
// that are not masked. A memory operand is near the ends of the pages
// that testdata/evexprobe.c maps: into one that may only be read, or
// from or into one that is not there.
//
// ROOMETTE_EVEX_CASES=file writes them (TestEVEXCases), evexprobe runs
// them on the processor, and with ROOMETTE_EVEX_RESULTS=its output
// TestEVEXProcessor runs them on the interpreter, or with
// ROOMETTE_EVEX_NATIVE=1 on the engine, and compares. ROOMETTE_EVEX_SEED
// says which cases, ROOMETTE_EVEX_COUNT how many.

const (
	evexCaseSize   = 2264
	evexResultSize = 2272
	evexCode       = 0x40000000
	evexData       = 0x50000000
)

type evexCase struct {
	code  []byte
	mxcsr uint32
	seed  uint32
	gpr   [16]uint64
	k     [8]uint64
	zmm   [32][64]byte
}

func (c *evexCase) bytes() []byte {
	b := make([]byte, evexCaseSize)
	b[0] = byte(len(c.code))
	copy(b[1:16], c.code)
	le.PutUint32(b[16:], c.mxcsr)
	le.PutUint32(b[20:], c.seed)
	for i, v := range c.gpr {
		le.PutUint64(b[24+8*i:], v)
	}
	for i, v := range c.k {
		le.PutUint64(b[152+8*i:], v)
	}
	for i := range c.zmm {
		copy(b[216+64*i:], c.zmm[i][:])
	}
	return b
}

// evexFormAt is a form of evexTable and where it is.
type evexFormAt struct {
	m, pp, code byte
	f           *evexForm
}

func evexAllForms() (forms []evexFormAt) {
	for m := range evexIndex {
		for pp := range evexIndex[m] {
			for code := range evexIndex[m][pp] {
				for _, k := range evexIndex[m][pp][code] {
					forms = append(forms, evexFormAt{byte(m + 1), byte(pp), byte(code), &evexTable[k]})
				}
			}
		}
	}
	return
}

// opmaskForms is the VEX forms of the opmask registers.
func opmaskForms() (forms []vexCase) {
	for m := range vexForms {
		for pp := range vexForms[m] {
			for code := range vexForms[m][pp] {
				for k := range vexForms[m][pp][code] {
					if f := &vexForms[m][pp][code][k]; f.feat >= vexAVX512F {
						forms = append(forms, vexCase{byte(m + 1), byte(pp), byte(code), f})
					}
				}
			}
		}
	}
	return
}

// evexGen makes the cases.
type evexGen struct {
	rng *rand.Rand
	c   *evexCase
}

// Registers that address memory, and that index it.
var (
	evexBases   = []int{3, 5, 6, 7, 9, 12, 13}
	evexIndexes = []int{0, 1, 2, 8, 10, 11, 14, 15}
)

// address picks where an operand of n bytes is, and alignment a for it,
// mostly in the pages that may be written, and near their ends.
func (g *evexGen) address(n, align int) uint64 {
	rng := g.rng
	switch k := rng.IntN(100); {
	case k < 40:
		return evexData + uint64(rng.IntN((8192-n)/align+1)*align)
	case k < 45: // from the page before them, which is not there
		return evexData - uint64(1+rng.IntN(n))&^uint64(align-1)
	case k < 60: // into the page that may only be read
		return evexData + 8192 - uint64(1+rng.IntN(n))&^uint64(align-1)
	case k < 75: // into the page that is not there
		return evexData + 3*4096 - uint64(1+rng.IntN(n))&^uint64(align-1)
	case k < 85:
		return evexData + 8192 + uint64(rng.IntN((4096-n)/align+1)*align)
	case k < 90:
		return evexData + 3*4096 + uint64(rng.IntN(64)*align)
	default: // the end of the first page
		return evexData + 4096 - uint64(1+rng.IntN(n))&^uint64(align-1)
	}
}

// memory encodes a memory operand at the address ea, with reg in ModRM.reg,
// whose 8-bit displacement counts in units of scale. It sets the registers
// that address it, and gives the ModRM and following bytes, the X and B
// bits, whether a 0x67 prefix goes before the instruction, and where a
// displacement relative to RIP is (-1 for none).
func (g *evexGen) memory(reg byte, ea uint64, scale int) (b []byte, xb, bb byte, addr32 bool, rip int) {
	rng, c := g.rng, g.c
	rip = -1
	if rng.IntN(20) == 0 {
		b = append([]byte{reg<<3 | 5}, le.AppendUint32(nil, 0)...)
		return b, 0, 0, false, 1
	}
	base := evexBases[rng.IntN(len(evexBases))]
	index := -1
	if rng.IntN(3) == 0 {
		index = evexIndexes[rng.IntN(len(evexIndexes))]
	}
	var disp int64
	mod := byte(0)
	switch k := rng.IntN(10); {
	case k < 4:
		disp, mod = int64(rng.IntN(17)-8)*int64(scale), 1
	case k < 7:
		disp, mod = int64(rng.IntN(8192)-4096), 2
	}
	if mod == 0 && base&7 == 5 {
		mod = 1
	}
	addr32 = rng.IntN(25) == 0
	var scaleBits byte
	value := ea - uint64(disp)
	if index >= 0 {
		scaleBits = byte(rng.IntN(4))
		iv := uint64(rng.IntN(64))
		c.gpr[index] = iv
		value -= iv << scaleBits
	}
	if addr32 {
		value |= rng.Uint64() << 32
	}
	c.gpr[base] = value
	bb = byte(base) >> 3
	if index >= 0 || base&7 == 4 {
		ix := byte(4)
		if index >= 0 {
			ix, xb = byte(index)&7, byte(index)>>3
		}
		b = []byte{mod<<6 | reg<<3 | 4, scaleBits<<6 | ix<<3 | byte(base)&7}
	} else {
		b = []byte{mod<<6 | reg<<3 | byte(base)&7}
	}
	switch mod {
	case 1:
		b = append(b, byte(disp/int64(scale)))
	case 2:
		b = le.AppendUint32(b, uint32(disp))
	}
	return b, xb, bb, addr32, -1
}

// evexInst makes one instruction of form fa.
func (g *evexGen) evexInst(fa evexFormAt) {
	rng, c := g.rng, g.c
	f := fa.f
	w := byte(rng.IntN(2))
	switch f.w {
	case w0:
		w = 0
	case w1:
		w = 1
	}
	mem := f.mod == 0 || f.mod == -1 && rng.IntN(5) < 2
	var lengths []byte
	for ll := range byte(3) {
		if f.vl == vlIG || f.vl&(1<<ll) != 0 {
			lengths = append(lengths, ll)
		}
	}
	ll := lengths[rng.IntN(len(lengths))]
	bc := byte(0)
	switch {
	case mem && f.bcst != 0 && rng.IntN(2) == 0:
		bc = 1
	case !mem && f.round != roundNone && rng.IntN(3) == 0:
		bc, ll = 1, byte(rng.IntN(4))
	}
	vl := 16 << ll
	if bc == 1 && !mem {
		vl = 64
	}
	if f.vl == vlIG {
		vl = 16
	}
	aaa := byte(0)
	if f.elem != 0 && (f.flags&efNeedMask != 0 || rng.IntN(3) != 0) {
		aaa = byte(1 + rng.IntN(7))
	}
	z := byte(0)
	if aaa != 0 && f.flags&efNoZero == 0 && !(mem && (f.args[0]&15 == eW || f.args[0]&15 == eM)) && rng.IntN(2) == 0 {
		z = 1
	}
	reg, vvvv := byte(rng.IntN(32)), byte(0)
	rmReg := byte(rng.IntN(32))
	imm := -1
	vsib := false
	for _, k := range f.args[:f.n] {
		switch k & 15 {
		case eH:
			vvvv = byte(rng.IntN(32))
		case eK:
			reg = byte(rng.IntN(8))
		case eG, eGq:
			reg = byte(rng.IntN(16))
		case eKU:
			rmReg = byte(rng.IntN(8))
		case eE, eEq, eR, eRq:
			rmReg = byte(rng.IntN(16))
		case eI:
			imm = rng.IntN(256)
		case eX:
			vsib = true
		}
	}
	if f.digit >= 0 {
		reg = byte(f.digit)
	}
	var body []byte
	var xb, bb, r2 byte
	addr32 := false
	rip := -1
	if mem {
		// The memory operand: its size, and what an 8-bit displacement
		// counts in.
		size := int(f.mem)
		for _, k := range f.args[:f.n] {
			switch k & 15 {
			case eW, eM, eX:
				if f.mem == 0 {
					size = evexSize(k&0xf0, vl, false)
				}
			case eE, eEq:
				if f.mem == 0 {
					size = 4
				}
			}
		}
		scale := size
		if f.disp != 0 {
			scale = int(f.disp)
		}
		if bc == 1 {
			size, scale = int(f.bcst), int(f.bcst)
		}
		align := 1
		if f.flags&efAligned != 0 && rng.IntN(6) != 0 {
			align = size
		} else if rng.IntN(2) == 0 {
			align = max(int(f.elem), 1)
		}
		if vsib {
			body, xb, bb, r2 = g.vsib(f, reg&7, vl, reg)
		} else {
			body, xb, bb, addr32, rip = g.memory(reg&7, g.address(size, align), scale)
		}
	} else {
		body = []byte{0xc0 | (reg&7)<<3 | rmReg&7}
		bb, xb = rmReg>>3&1, rmReg>>4&1
	}
	r, rr := reg>>3&1, reg>>4&1
	vbit := vvvv >> 4 & 1
	if vsib {
		vbit = r2 // V' extends the index
	}
	p0 := (r^1)<<7 | (xb^1)<<6 | (bb^1)<<5 | (rr^1)<<4 | fa.m
	p1 := w<<7 | (^vvvv&15)<<3 | 4 | fa.pp
	p2 := z<<7 | ll<<5 | bc<<4 | (vbit^1)<<3 | aaa
	code := []byte{}
	if addr32 {
		code = append(code, 0x67)
	}
	code = append(code, 0x62, p0, p1, p2, fa.code)
	start := len(code)
	code = append(code, body...)
	if imm >= 0 {
		code = append(code, byte(imm))
	}
	if rip >= 0 {
		ea := g.address(max(int(f.mem), 16), 1)
		le.PutUint32(code[start+rip:], uint32(ea-evexCode-uint64(len(code))))
	}
	c.code = code
}

// vsib encodes a memory operand with a vector of indexes, which is not
// the data register reg, and sets the indexes, mostly into the pages that
// may be written.
func (g *evexGen) vsib(f *evexForm, regBits byte, vl int, reg byte) (b []byte, xb, bb, v2 byte) {
	rng, c := g.rng, g.c
	index := byte(rng.IntN(32))
	for index == reg {
		index = byte(rng.IntN(32))
	}
	w := 4
	switch f.op {
	case x.VPGATHERQD, x.VPGATHERQQ, x.VGATHERQPS, x.VGATHERQPD, x.VPSCATTERQD, x.VPSCATTERQQ, x.VSCATTERQPS, x.VSCATTERQPD:
		w = 8
	}
	scale := byte(rng.IntN(4))
	base := evexBases[rng.IntN(len(evexBases))]
	mod := byte(1 + rng.IntN(2))
	disp := int64(rng.IntN(17)-8) * int64(f.mem)
	if mod == 2 {
		disp = int64(rng.IntN(512))
	}
	c.gpr[base] = evexData - uint64(disp)
	limit := 8192
	if rng.IntN(4) == 0 {
		limit = 16384
	}
	for j := 0; j < 64; j += w {
		v := uint64(rng.IntN(limit-int(f.mem))) >> scale
		if rng.IntN(8) == 0 {
			v = -v
		}
		setLane(c.zmm[index][j:], w, v)
	}
	b = []byte{mod<<6 | regBits<<3 | 4, scale<<6 | (index&7)<<3 | byte(base)&7}
	if mod == 1 {
		b = append(b, byte(disp/int64(f.mem)))
	} else {
		b = le.AppendUint32(b, uint32(disp))
	}
	return b, index >> 3 & 1, byte(base) >> 3, index >> 4 & 1
}

// opmaskInst makes one VEX instruction of the opmask registers.
func (g *evexGen) opmaskInst(vc vexCase) {
	rng := g.rng
	f := vc.f
	l := byte(0)
	if f.l == l1 {
		l = 1
	}
	w := byte(0)
	if f.w == w1 {
		w = 1
	}
	reg, vvvv, rm := byte(rng.IntN(8)), byte(0), byte(rng.IntN(8))
	mem, imm := f.mod == 0, -1
	for _, k := range f.args[:f.n] {
		switch k {
		case oKH:
			vvvv = byte(rng.IntN(8))
		case oG, oGq, oR, oRq:
			if k == oG || k == oGq {
				reg = byte(rng.IntN(16))
			} else {
				rm = byte(rng.IntN(16))
			}
		case oKW:
			mem = rng.IntN(3) == 0
		case oI:
			imm = rng.IntN(256)
		}
	}
	var body []byte
	var xb, bb byte
	addr32 := false
	if mem {
		size := int(f.mem[0])
		body, xb, bb, addr32, _ = g.memory(reg&7, g.address(size, 1), 1)
		for body[0]&0xc7 == 5 {
			body, xb, bb, addr32, _ = g.memory(reg&7, g.address(size, 1), 1)
		}
	} else {
		body = []byte{0xc0 | (reg&7)<<3 | rm&7}
		bb = rm >> 3
	}
	code := []byte{}
	if addr32 {
		code = append(code, 0x67)
	}
	code = append(code, 0xc4, (reg>>3^1)<<7|(xb^1)<<6|(bb^1)<<5|vc.m, w<<7|(^vvvv&15)<<3|l<<2|vc.pp, vc.code)
	code = append(code, body...)
	if imm >= 0 {
		code = append(code, byte(imm))
	}
	g.c.code = code
}

// state gives the case its registers and MXCSR.
func (g *evexGen) state() {
	rng, c := g.rng, g.c
	for r := range c.zmm {
		switch k := rng.IntN(8); {
		case k < 5:
			fpNumbers(rng, c.zmm[r][:], 4+4*rng.IntN(2))
		case k < 6:
			// Small numbers: indexes, counts, bytes that saturate.
			n := 1 << rng.IntN(4)
			for j := 0; j < 64; j += n {
				setLane(c.zmm[r][j:], n, uint64(rng.IntN(80))-uint64(rng.IntN(2)*40))
			}
		default:
			for j := range c.zmm[r] {
				c.zmm[r][j] = byte(rng.Uint32())
			}
		}
	}
	for i := range c.k {
		switch rng.IntN(5) {
		case 0:
			c.k[i] = ^uint64(0)
		case 1:
			c.k[i] = 1 << rng.IntN(64)
		default:
			c.k[i] = rng.Uint64() >> (rng.IntN(4) * 16)
		}
	}
	for i := range c.gpr {
		c.gpr[i] = []uint64{0, 1, ^uint64(0), 1 << 31, 1 << 63, 1<<53 + 1, 1<<24 + 1, rng.Uint64(), uint64(rng.Int32())}[rng.IntN(9)]
	}
	c.mxcsr = 0x1f80 | uint32(rng.IntN(4))<<13
	if rng.IntN(5) == 0 {
		c.mxcsr |= mxcsrDAZ
	}
	if rng.IntN(5) == 0 {
		c.mxcsr |= mxcsrFTZ
	}
	switch k := rng.IntN(20); {
	case k < 5:
		c.mxcsr &^= 1 << (7 + rng.IntN(6))
	case k < 7:
		c.mxcsr &^= uint32(rng.IntN(64)) << 7
	}
	if rng.IntN(8) == 0 {
		c.mxcsr |= uint32(rng.IntN(64))
	}
}

// evexCases makes count cases from seed, the forms one after another.
func evexCases(seed uint64, count int) []evexCase {
	g := &evexGen{rng: rand.New(rand.NewPCG(seed, 17))}
	forms, kforms := evexAllForms(), opmaskForms()
	cases := make([]evexCase, count)
	for k := range cases {
		c := &cases[k]
		g.c = c
		c.seed = uint32(seed)<<20 ^ uint32(k)
		g.state()
		if n := len(forms) + len(kforms); k%n < len(forms) {
			g.evexInst(forms[k%n])
		} else {
			g.opmaskInst(kforms[k%n-len(forms)])
		}
	}
	return cases
}

// The memory as evexprobe.c fills it.
var evexSpecials = []uint64{
	0, 0x8000000000000000, 0x7ff0000000000000, 0xfff0000000000000, 0x7ff8000000000000,
	0x7ff4000000000000, 1, 0x000fffffffffffff, 0x3ff0000000000000, 0xbff0000000000000,
	0x7fefffffffffffff, 0x0010000000000000, 0x3f8000007f800000, 0xff80000000000001,
	0x7fc000007fa00000, 0x8000000000000000, 0x7f7fffff00800000, 0x4b000000cf000000,
}

func evexFill(b []byte, seed uint32) {
	s := uint64(seed)*0x9e3779b97f4a7c15 + 1
	for i := 0; i < len(b); i += 8 {
		s ^= s >> 12
		s ^= s << 25
		s ^= s >> 27
		v := s * 0x2545f4914f6cdd1d
		if v>>60 == 0 {
			v = evexSpecials[(v>>32)%uint64(len(evexSpecials))]
		}
		le.PutUint64(b[i:], v)
	}
}

// evexMemory is the memory of evexprobe.c: the code, two pages that may be
// written, one that may only be read and one that is not there; the page
// before the two is not there either.
type evexMemory struct {
	code [4096]byte
	data [3][4096]byte
}

func (*evexMemory) SetAddressSpace(uint64, uint64) {}
func (m *evexMemory) UserPage(addr uint64, access uint32) []byte {
	switch p := addr >> 12; {
	case p == evexCode>>12 && access != 1:
		return m.code[:]
	case p == evexData>>12, p == evexData>>12+1:
		return m.data[p-evexData>>12][:]
	case p == evexData>>12+2 && access == 0:
		return m.data[2][:]
	}
	return nil
}

// For the conversion control only the FP result matters. Redirect a write
// to an inaccessible page into a page evexRun initializes for each case.
type writableEVEXMemory struct{ *evexMemory }

func (m writableEVEXMemory) UserPage(addr uint64, access uint32) []byte {
	if access == 1 {
		return m.data[0][:]
	}
	return m.evexMemory.UserPage(addr, access)
}

func newEVEXCPU() (*CPU, *evexMemory, *registers) {
	m := &evexMemory{}
	evexFill(m.data[2][:], 0)
	c := New(make([]byte, 4096), m)
	c.SetISA(^uint64(0))
	r := c.frame(128)
	r.fpuCW, r.fpuTW = 0x37f, 0xffff
	r.xcr0 = taskXCR0()
	return c, m, r
}

// evexRun runs a case on c, and returns what evexprobe.c records.
func evexRun(c *CPU, m *evexMemory, r *registers, ec *evexCase) []byte {
	clear(m.code[:32])
	copy(m.code[:], ec.code)
	copy(m.code[len(ec.code):], []byte{0x0f, 0x0b})
	// The two pages are one sequence.
	var both [8192]byte
	evexFill(both[:], ec.seed)
	copy(m.data[0][:], both[:4096])
	copy(m.data[1][:], both[4096:])
	c.Flush(0, 0)
	r.rip, r.flags, r.mxcsr = evexCode, 0x202, ec.mxcsr
	r.gpr, r.k = ec.gpr, ec.k
	for i := range r.zmm {
		r.zmm[i] = ec.zmm[i]
	}
	out := make([]byte, evexResultSize)
	sig, addr := uint32(0xff), uint64(0)
	switch run(c, 1<<20) {
	case illegal:
		sig = 4
	case fault:
		sig, addr = 11, le.Uint64(c.ram[48:])
	case gpf:
		sig = 11
	case fpe:
		sig, addr = 8, uint64(uint32(le.Uint64(c.ram[56:])))
	}
	le.PutUint32(out[0:], sig)
	le.PutUint32(out[4:], uint32(r.rip-evexCode))
	le.PutUint64(out[8:], addr)
	le.PutUint32(out[16:], r.mxcsr)
	le.PutUint32(out[20:], uint32(r.flags&ArithmeticFlags))
	for i, v := range r.gpr {
		le.PutUint64(out[24+8*i:], v)
	}
	for i, v := range r.k {
		le.PutUint64(out[152+8*i:], v)
	}
	for i := range r.zmm {
		copy(out[216+64*i:], r.zmm[i][:])
	}
	h := fnv.New64a()
	h.Write(m.data[0][:])
	h.Write(m.data[1][:])
	le.PutUint64(out[2264:], h.Sum64())
	return out
}

func evexSeed() uint64 {
	if s, err := strconv.ParseUint(os.Getenv("ROOMETTE_EVEX_SEED"), 10, 64); err == nil {
		return s
	}
	return 1
}

func evexCount() int {
	if n, err := strconv.Atoi(os.Getenv("ROOMETTE_EVEX_COUNT")); err == nil {
		return n
	}
	return 20000
}

func TestEVEXCases(t *testing.T) {
	out := os.Getenv("ROOMETTE_EVEX_CASES")
	if out == "" || os.Getenv("ROOMETTE_EVEX_RESULTS") != "" {
		t.Skip("ROOMETTE_EVEX_CASES names the file to write")
	}
	var b bytes.Buffer
	for _, c := range evexCases(evexSeed(), evexCount()) {
		b.Write(c.bytes())
	}
	if err := os.WriteFile(out, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Every case is one instruction that the decoder knows, of the length that
// the generator made.
func TestEVEXCasesDecode(t *testing.T) {
	for k, c := range evexCases(3, 4000) {
		i, err := Decode(c.code)
		if err != nil || i.Len != len(c.code) {
			t.Fatalf("case %d: % x decodes to %v (%v), length %d", k, c.code, i, err, i.Len)
		}
	}
}

// evexProblems gathers the cases where got is not what the processor
// recorded, by instruction.
type evexProblems map[string][]string

// sameDeadFlags gives got, which translated code left, the flags of want if
// the case ended in a fault: they may be dead there (ExactFlags).
func sameDeadFlags(want, got []byte) {
	if !ExactFlags && le.Uint32(want) != 0 {
		copy(got[20:24], want[20:24])
	}
}

func (p evexProblems) add(ec *evexCase, want, got []byte, who string) {
	i, _ := Decode(ec.code)
	var what []string
	if !bytes.Equal(want[:16], got[:16]) {
		what = append(what, fmt.Sprintf("signal %d at %#x addr %#x, %s %d at %#x addr %#x", le.Uint32(want), le.Uint32(want[4:]), le.Uint64(want[8:]),
			who, le.Uint32(got), le.Uint32(got[4:]), le.Uint64(got[8:])))
	}
	if !bytes.Equal(want[16:24], got[16:24]) {
		what = append(what, fmt.Sprintf("mxcsr %#x flags %#x, %s %#x %#x", le.Uint32(want[16:]), le.Uint32(want[20:]), who, le.Uint32(got[16:]), le.Uint32(got[20:])))
	}
	for g := range 16 {
		if a, b := le.Uint64(want[24+8*g:]), le.Uint64(got[24+8*g:]); a != b {
			what = append(what, fmt.Sprintf("%v %#x, %s %#x", x.RAX+x.Reg(g), a, who, b))
		}
	}
	for k := range 8 {
		if a, b := le.Uint64(want[152+8*k:]), le.Uint64(got[152+8*k:]); a != b {
			what = append(what, fmt.Sprintf("k%d %#x (was %#x), %s %#x", k, a, ec.k[k], who, b))
		}
	}
	var in []string
	for z := range 32 {
		if a, b := want[216+64*z:280+64*z], got[216+64*z:280+64*z]; !bytes.Equal(a, b) {
			what = append(what, fmt.Sprintf("zmm%d %x\n        %s %x\n        was %x", z, a, who, b, ec.zmm[z]))
		}
	}
	if le.Uint64(want[2264:]) != le.Uint64(got[2264:]) {
		what = append(what, "memory")
	}
	for _, a := range i.Args {
		if n, _, ok := VectorReg(a); ok {
			in = append(in, fmt.Sprintf("zmm%d %x", n, ec.zmm[n]))
		}
		if m, ok := a.(x.Mem); ok && m.Index != 0 {
			if n, _, ok := VectorReg(m.Index); ok {
				in = append(in, fmt.Sprintf("index zmm%d %x", n, ec.zmm[n]))
			}
		}
	}
	for _, a := range i.Args {
		if m, ok := a.(x.Mem); ok {
			if _, _, vsib := VectorReg(m.Index); !vsib {
				in = append(in, fmt.Sprintf("at %#x", evexAddress(ec, &i, m)))
			}
		}
	}
	p[i.Op.String()] = append(p[i.Op.String()], fmt.Sprintf("% x  %v%s mxcsr %#x k%d %#x\n      in %s\n      %s",
		ec.code, i, evexDecoration(&i), ec.mxcsr, evexMask(&i), ec.k[evexMask(&i)], strings.Join(in, "\n         "), strings.Join(what, "\n      ")))
}

// evexAddress is where the memory operand m of a case's instruction is.
func evexAddress(ec *evexCase, i *x.Inst, m x.Mem) uint64 {
	reg := func(r x.Reg) uint64 {
		if r == x.RIP {
			return evexCode + uint64(i.Len)
		}
		if n, size, _ := RegInfo(r); n >= 0 {
			return ec.gpr[n] & Mask(size)
		}
		return 0
	}
	ea := reg(m.Base) + reg(m.Index)*uint64(m.Scale) + uint64(m.Disp)
	if i.AddrSize == 32 {
		ea = uint64(uint32(ea))
	}
	return ea
}

// evexDecoration is what the prefix says besides the operands.
func evexDecoration(i *x.Inst) string {
	if !IsEVEX(i) {
		return ""
	}
	s := fmt.Sprintf(" vl%d", evexVL(i)*8)
	if k := evexMask(i); k != 0 {
		s += fmt.Sprintf(" {k%d}", k)
	}
	if i.Zeroing {
		s += " {z}"
	}
	if i.Broadcast {
		s += " {1to}"
	}
	if i.SAE {
		s += fmt.Sprintf(" {sae rc%d}", i.Rounding)
	}
	return s
}

func (p evexProblems) report(t *testing.T) {
	var names []string
	for k := range p {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		v := p[k]
		t.Errorf("%s: %d, e.g.\n  %s", k, len(v), strings.Join(v[:min(vexShow, len(v))], "\n  "))
	}
}

// evexTally counts, for each instruction, the cases of each kind: with
// memory, at each vector length, with an opmask, zeroing, a broadcast, a
// rounding or no exception, and those that ended in a fault.
type evexTally map[string]*[10]int

var evexTallyNames = [10]string{"cases", "memory", "128", "256", "512", "opmask", "zeroing", "bcst", "sae/er", "faults"}

func (tl evexTally) add(ec *evexCase, result []byte) {
	i, _ := Decode(ec.code)
	name := i.Op.String()
	if tl[name] == nil {
		tl[name] = new([10]int)
	}
	n := tl[name]
	n[0]++
	for _, a := range i.Args {
		if _, ok := a.(x.Mem); ok {
			n[1]++
		}
	}
	if IsEVEX(&i) {
		n[1+bitsLen(evexVL(&i)/16)]++
		if evexMask(&i) != 0 {
			n[5]++
		}
		if i.Zeroing {
			n[6]++
		}
		if i.Broadcast {
			n[7]++
		}
		if i.SAE {
			n[8]++
		}
	}
	if s := le.Uint32(result); s != 4 || le.Uint32(result[4:]) != uint32(len(ec.code)) {
		n[9]++
	}
}

func bitsLen(v int) int {
	n := 0
	for ; v > 0; v >>= 1 {
		n++
	}
	return n
}

func (tl evexTally) String() string {
	var names []string
	for k := range tl {
		names = append(names, k)
	}
	sort.Strings(names)
	var b strings.Builder
	fmt.Fprintf(&b, "%-18s", "instruction")
	for _, h := range evexTallyNames {
		fmt.Fprintf(&b, " %7s", h)
	}
	b.WriteString("\n")
	var total [10]int
	for _, k := range names {
		fmt.Fprintf(&b, "%-18s", k)
		for j, v := range tl[k] {
			fmt.Fprintf(&b, " %7d", v)
			total[j] += v
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "%-18s", fmt.Sprintf("%d in all", len(names)))
	for _, v := range total {
		fmt.Fprintf(&b, " %7d", v)
	}
	b.WriteString("\n")
	return b.String()
}

// genoaStoreFault checks the two store-fault differences observed between
// the reference Xeon (Emerald Rapids) and EPYC Genoa. Both must report the
// predicted fault and leave identical registers, flags and memory.
func genoaStoreFault(c *CPU, m *evexMemory, r *registers, ec *evexCase, hw, guest []byte) bool {
	if le.Uint32(hw) != 11 || le.Uint32(hw[4:]) != 0 || le.Uint32(guest[4:]) != 0 ||
		le.Uint32(hw[16:]) != ec.mxcsr || !bytes.Equal(hw[20:], guest[20:]) {
		return false
	}
	i, err := Decode(ec.code)
	if err != nil || !IsEVEX(&i) {
		return false
	}
	dest, ok := i.Args[0].(x.Mem)
	if !ok {
		return false
	}
	n := int(evexOf(&i).elem)
	if n == 0 || i.MemBytes < n {
		return false
	}
	k := evexMask(&i)
	active := ^uint64(0) >> (64 - i.MemBytes/n)
	if k != 0 {
		active &= ec.k[k]
	}
	switch i.Op {
	case x.VCOMPRESSPS, x.VCOMPRESSPD, x.VPCOMPRESSD, x.VPCOMPRESSQ:
		active = (uint64(1) << bits.OnesCount64(active)) - 1 // packed destination
	case x.VMOVDQU8, x.VMOVDQU16, x.VMOVDQU32, x.VMOVDQU64, x.VMOVUPS, x.VMOVUPD,
		x.VPMOVWB, x.VPMOVDB, x.VPMOVQB, x.VPMOVDW, x.VPMOVQW, x.VPMOVQD,
		x.VPMOVSWB, x.VPMOVSDB, x.VPMOVSQB, x.VPMOVSDW, x.VPMOVSQW, x.VPMOVSQD,
		x.VPMOVUSWB, x.VPMOVUSDB, x.VPMOVUSQB, x.VPMOVUSDW, x.VPMOVUSQW, x.VPMOVUSQD,
		x.VCVTPS2PH:
	default:
		return false
	}
	// Genoa names the first selected byte it cannot write. For a masked
	// store Emerald Rapids checks the first and last selected bytes.
	va := evexAddress(ec, &i, dest)
	writable := func(a uint64) bool { return a >= evexData && a < evexData+8192 }
	var firstFault uint64
	for b := 0; b < i.MemBytes; b++ {
		if active>>(b/n)&1 != 0 && !writable(va+uint64(b)) {
			firstFault = va + uint64(b)
			break
		}
	}
	if firstFault == 0 || le.Uint64(hw[8:]) != firstFault {
		return false
	}
	guestFault := firstFault
	if k != 0 && writable(va+uint64(bits.TrailingZeros64(active)*n)) {
		guestFault = va + uint64(bits.Len64(active)*n-1)
	}
	mxcsr := ec.mxcsr
	if i.Op == x.VCVTPS2PH {
		// Emerald Rapids converts before checking the destination. Make
		// it writable to isolate the exact FP status and exception.
		c.mem = writableEVEXMemory{m}
		control := evexRun(c, m, r, ec)
		c.mem = m
		mxcsr = le.Uint32(control[16:])
		if le.Uint32(control) == 8 {
			return bytes.Equal(guest[:20], control[:20])
		}
		if le.Uint32(control) != 4 || le.Uint32(control[4:]) != uint32(i.Len) {
			return false
		}
	}
	return le.Uint32(guest) == 11 && le.Uint64(guest[8:]) == guestFault && le.Uint32(guest[16:]) == mxcsr
}

// The five store faults from 4096 seed-1 cases and the fourteen where
// Genoa and the recorded Xeon differ in 10000 seed-21 cases. Each row is
// seed, index, fault address, MXCSR and the hash of the full Genoa record.
func TestEVEXGenoaStoreFaults(t *testing.T) {
	data, err := os.ReadFile("testdata/evex_genoa_faults.txt")
	if err != nil {
		t.Fatal(err)
	}
	withV4(t)
	c, m, r := newEVEXCPU()
	defer c.Close()
	var cases []evexCase
	var lastSeed uint64
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		var seed, addr uint64
		var index int
		var mxcsr, hash uint32
		if _, err := fmt.Sscanf(line, "%d %d %x %x %x", &seed, &index, &addr, &mxcsr, &hash); err != nil {
			t.Fatal(err)
		}
		if seed != lastSeed {
			cases = evexCases(seed, 10000)
			lastSeed = seed
		}
		ec := &cases[index]
		guest := evexRun(c, m, r, ec)
		hw := bytes.Clone(guest)
		le.PutUint32(hw, 11)
		le.PutUint32(hw[4:], 0)
		le.PutUint64(hw[8:], addr)
		le.PutUint32(hw[16:], mxcsr)
		if fpHash(hw) != hash || bytes.Equal(hw, guest) || !genoaStoreFault(c, m, r, ec, hw, guest) {
			t.Errorf("seed %d case %d: store fault differs from the processor recordings", seed, index)
		}
		// A different fault address, FP status, general register or
		// memory checksum is still a mismatch on either processor.
		for _, off := range []int{8, 16, 24, 2264} {
			hw[off] ^= 1
			if genoaStoreFault(c, m, r, ec, hw, guest) {
				t.Errorf("seed %d case %d: accepted a difference at byte %d", seed, index, off)
			}
			hw[off] ^= 1
		}
	}
}

// TestEVEXProcessor compares the interpreter, or with ROOMETTE_EVEX_NATIVE=1
// the engine, with what testdata/evexprobe.c recorded. With
// ROOMETTE_EVEX_TABLE=file it writes how many cases of each kind each
// instruction had there, and with ROOMETTE_EVEX_GOLDEN=file the hashes of
// the results as TestEVEXGolden reads them. ROOMETTE_EVEX_PROCESSOR=genoa
// also checks that processor's distinct store-fault behavior.
func TestEVEXProcessor(t *testing.T) {
	file := os.Getenv("ROOMETTE_EVEX_RESULTS")
	if file == "" {
		t.Skip("ROOMETTE_EVEX_RESULTS names what testdata/evexprobe.c printed")
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) == 0 || len(want)%evexResultSize != 0 {
		t.Fatalf("incomplete EVEX recording of %d bytes", len(want))
	}
	processor := os.Getenv("ROOMETTE_EVEX_PROCESSOR")
	if processor != "" && processor != "genoa" {
		t.Fatalf("unknown EVEX processor %q", processor)
	}
	withV4(t)
	c, m, r := newEVEXCPU()
	defer c.Close()
	who := "interpreter"
	if os.Getenv("ROOMETTE_EVEX_NATIVE") == "1" {
		c.EnableNative()
		who = "engine"
	}
	cases := evexCases(evexSeed(), len(want)/evexResultSize)
	problems, tally := evexProblems{}, evexTally{}
	agree, vendor := 0, 0
	for k := range cases {
		w := want[k*evexResultSize : (k+1)*evexResultSize]
		le.PutUint32(w[20:], le.Uint32(w[20:])&uint32(ArithmeticFlags))
		got := evexRun(c, m, r, &cases[k])
		if who == "engine" {
			sameDeadFlags(w, got)
		}
		tally.add(&cases[k], w)
		if bytes.Equal(w, got) {
			agree++
		} else if processor == "genoa" && genoaStoreFault(c, m, r, &cases[k], w, got) {
			vendor++
		} else {
			problems.add(&cases[k], w, got, who)
		}
	}
	problems.report(t)
	t.Logf("processor records: %d/%d identical, %d verified Genoa store faults, %d instructions translated", agree, len(cases), vendor, c.NativeInstructions)
	if out := os.Getenv("ROOMETTE_EVEX_TABLE"); out != "" {
		if err := os.WriteFile(out, []byte(tally.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out := os.Getenv("ROOMETTE_EVEX_GOLDEN"); out != "" {
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		var head [12]byte
		le.PutUint64(head[:], evexSeed())
		le.PutUint32(head[8:], uint32(len(cases)))
		z.Write(head[:])
		for k := range cases {
			var h [4]byte
			le.PutUint32(h[:], fpHash(want[k*evexResultSize:(k+1)*evexResultSize]))
			z.Write(h[:])
		}
		z.Close()
		if err := os.WriteFile(out, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestEVEXGolden runs cases of the oracle on the interpreter and on the
// engine, and compares them with the hashes of what an Intel Xeon
// (Emerald Rapids) recorded: testdata/evex_xeon.gz.
func TestEVEXGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/evex_xeon.gz")
	if err != nil {
		t.Skip(err)
	}
	z, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(z)
	if err != nil || len(b) < 12 {
		t.Fatal("testdata/evex_xeon.gz", err)
	}
	seed, count := le.Uint64(b), int(le.Uint32(b[8:]))
	hashes := b[12:]
	if len(hashes) != 4*count {
		t.Fatal("testdata/evex_xeon.gz is short")
	}
	withV4(t)
	cases := evexCases(seed, count)
	interpreted := make([][]byte, count)
	for _, native := range []bool{false, true} {
		c, m, r := newEVEXCPU()
		who := "interpreter"
		if native {
			c.EnableNative()
			if c.eng == nil || !c.eng.ready() {
				c.Close()
				continue
			}
			who = "engine"
		}
		problems := evexProblems{}
		for k := range cases {
			got := evexRun(c, m, r, &cases[k])
			if native && interpreted[k] != nil {
				sameDeadFlags(interpreted[k], got)
			}
			if fpHash(got) == le.Uint32(hashes[4*k:]) {
				if !native {
					interpreted[k] = got
				}
				continue
			}
			want := interpreted[k]
			if native && want != nil && fpFlagsDiffer() {
				// The same but for the exceptions raised (fpFlagsDiffer).
				g := append([]byte(nil), got...)
				le.PutUint32(g[16:], le.Uint32(g[16:])&^0x3f|le.Uint32(want[16:])&0x3f)
				if bytes.Equal(g, want) {
					continue
				}
			}
			if want == nil {
				want = make([]byte, evexResultSize)
			}
			problems.add(&cases[k], want, got, who)
		}
		problems.report(t)
		t.Logf("%s: %d cases, %d instructions translated", who, count, c.NativeInstructions)
		c.Close()
	}
}

// Every form of evex.go and every VEX form of the opmask registers has
// cases of the oracle, and each that may have them, cases with an opmask,
// with zeroing, a broadcast, a rounding, memory and at each vector length.
func TestEVEXCoverage(t *testing.T) {
	tally := map[*evexForm]*[10]int{}
	cases := evexCases(1, 50000)
	for k := range cases {
		i, err := Decode(cases[k].code)
		if err != nil || !IsEVEX(&i) {
			continue
		}
		f := evexOf(&i)
		if tally[f] == nil {
			tally[f] = new([10]int)
		}
		n := tally[f]
		n[0]++
		n[1+bitsLen(evexVL(&i)/16)]++
		for _, a := range i.Args {
			if _, ok := a.(x.Mem); ok {
				n[1]++
			}
		}
		n[5] += btoi(evexMask(&i) != 0)
		n[6] += btoi(i.Zeroing)
		n[7] += btoi(i.Broadcast)
		n[8] += btoi(i.SAE)
	}
	for _, fa := range evexAllForms() {
		f := fa.f
		n := tally[f]
		if n == nil {
			t.Errorf("%v (%x %x %02x): no cases", f.op, fa.m, fa.pp, fa.code)
			continue
		}
		var missing []string
		need := func(j int, cond bool) {
			if cond && n[j] == 0 {
				missing = append(missing, evexTallyNames[j])
			}
		}
		need(1, f.mod != 3)
		need(5, f.elem != 0)
		need(6, f.elem != 0 && f.flags&efNoZero == 0 && f.args[0]&15 != eM)
		need(7, f.bcst != 0)
		need(8, f.round != roundNone)
		for ll := range 3 {
			need(2+ll, f.vl != vlIG && f.vl&(1<<ll) != 0)
		}
		if len(missing) > 0 {
			t.Errorf("%v (%x %x %02x): no cases of %s", f.op, fa.m, fa.pp, fa.code, strings.Join(missing, ", "))
		}
	}
}

package x64

import (
	"math/rand/v2"
	"testing"

	x "golang.org/x/arch/x86/x86asm"
)

// Random programs of AVX-512, with the opmask instructions, AVX, SSE and
// general instructions between them, run as random_test.go runs its own,
// in loops too. On a host without AVX-512 the translator computes them with
// AVX2 (translate_evex_amd64.go), and a host with it does both.
func TestRandomEVEXPrograms(t *testing.T) { randomEVEXPrograms(t) }

// With the budget in slices, which end in the loops: a block that has halves
// of ZMM registers in host registers then leaves by a fault, and the frame
// gets the halves and the guest's own values of those registers.
func TestRandomEVEXSliced(t *testing.T) {
	defer func() { slicedRandom = false }()
	slicedRandom = true
	randomEVEXPrograms(t)
}

func randomEVEXPrograms(t *testing.T) {
	withV4(t)
	hosts := []bool{false}
	if hostZMM() {
		hosts = []bool{true, false}
	}
	for _, zmm := range hosts {
		name := "without AVX-512"
		if zmm {
			name = "with AVX-512"
		}
		t.Run(name, func(t *testing.T) {
			defer func(was bool) { HostAVX512 = was }(HostAVX512)
			HostAVX512 = zmm
			randomProgramsOf(t, 3000, randomEVEXCode)
		})
	}
}

// Without AVX-512, as when the upper halves of the registers that a block
// writes with fewer bits were zeros.
func TestRandomEVEXZeroUnknown(t *testing.T) {
	withV4(t)
	defer func(was bool) { HostAVX512, zeroUnknown = was, false }(HostAVX512)
	HostAVX512, zeroUnknown = false, true
	randomProgramsOf(t, 1000, randomEVEXCode)
}

var (
	randomEVEXForms   []evexFormAt
	randomOpmaskForms []vexCase
)

// randomEVEXCode makes a program of about count instructions, most of them
// of AVX-512, sometimes in a loop that runs a few times.
func randomEVEXCode(seed, at uint64, count int) *randomProgram {
	if randomEVEXForms == nil {
		for _, fa := range evexAllForms() {
			vsib := false
			for _, k := range fa.f.args[:fa.f.n] {
				vsib = vsib || k&15 == eX
			}
			if !vsib {
				randomEVEXForms = append(randomEVEXForms, fa)
			}
		}
		randomOpmaskForms = opmaskForms()
	}
	p := &randomProgram{rng: rand.New(rand.NewPCG(seed, 11)), at: at, before: map[uint64]uint64{}}
	one := func() {
		switch k := p.rng.IntN(100); {
		case k < 55:
			p.evexInst()
		case k < 70:
			p.opmaskInst()
		case k < 80:
			p.vexInst()
		case k < 83:
			p.begin()
			p.b = append(p.b, 0xc5, 0xf8|byte(p.rng.IntN(2))<<2, 0x77) // VZEROUPPER, VZEROALL
		case k < 90:
			p.simd()
		default:
			p.defined()
		}
	}
	loop := -1
	for len(p.note) < count {
		switch {
		case loop < 0 && p.chance(8):
			// A loop of three to six times, counted at [rsp-64].
			p.begin()
			p.b = append(p.b, 0xc7, 0x44, 0x24, 0xc0)
			p.b = le.AppendUint32(p.b, uint32(3+p.rng.IntN(4)))
			loop = len(p.b)
		case loop >= 0 && p.chance(15):
			p.begin()
			p.b = append(p.b, 0xff, 0x4c, 0x24, 0xc0) // dec dword [rsp-64]
			p.begin()
			if back := loop - (len(p.b) + 2); back >= -128 {
				p.b = append(p.b, 0x75, byte(back))
			} else {
				p.b = append(p.b, 0x0f, 0x85)
				p.b = le.AppendUint32(p.b, uint32(loop-(len(p.b)+4)))
			}
			loop = -1
		case p.chance(10):
			p.condition(one)
		default:
			one()
		}
	}
	p.before[at+uint64(len(p.b))] = 0
	return p
}

// evexInst puts an instruction of one of the forms of evex.go, but of those
// that address memory with a vector of indexes.
func (p *randomProgram) evexInst() {
	fa := randomEVEXForms[p.rng.IntN(len(randomEVEXForms))]
	f := fa.f
	w := byte(p.rng.IntN(2))
	switch f.w {
	case w0:
		w = 0
	case w1:
		w = 1
	}
	mem := f.mod == 0 || f.mod == -1 && p.chance(35)
	var lengths []byte
	for ll := range byte(3) {
		if f.vl == vlIG || f.vl&(1<<ll) != 0 {
			lengths = append(lengths, ll)
		}
	}
	ll := lengths[p.rng.IntN(len(lengths))]
	bc := byte(0)
	switch {
	case mem && f.bcst != 0 && p.chance(30):
		bc = 1
	case !mem && f.round != roundNone && p.chance(5):
		bc, ll = 1, byte(p.rng.IntN(4))
	}
	vl := 16 << ll
	if f.vl == vlIG {
		vl = 16
	}
	aaa := byte(0)
	if f.elem != 0 && (f.flags&efNeedMask != 0 || p.chance(50)) {
		aaa = byte(1 + p.rng.IntN(7))
	}
	z := byte(0)
	if aaa != 0 && f.flags&efNoZero == 0 && !(mem && (f.args[0]&15 == eW || f.args[0]&15 == eM)) && p.chance(40) {
		z = 1
	}
	// Registers 16 to 31 mostly, as the C library's functions have them.
	vec := func() byte {
		if p.chance(60) {
			return byte(16 + p.rng.IntN(16))
		}
		return byte(p.rng.IntN(16))
	}
	reg, vvvv, rmReg := vec(), byte(0), vec()
	imm := -1
	for j, k := range f.args[:f.n] {
		switch k & 15 {
		case eH:
			vvvv = vec()
		case eK:
			reg = byte(p.rng.IntN(8))
		case eG, eGq:
			reg = byte(p.rng.IntN(16))
			if j == 0 {
				reg = byte(p.pick(randomData))
			}
		case eKU:
			rmReg = byte(p.rng.IntN(8))
		case eE, eEq, eR, eRq:
			rmReg = byte(p.rng.IntN(16))
			if j == 0 {
				rmReg = byte(p.pick(randomData))
			}
		case eI:
			imm = p.rng.IntN(256)
		}
	}
	if f.digit >= 0 {
		reg = byte(f.digit)
	}
	var rm randomOperand
	if mem {
		size := int(f.mem)
		for _, k := range f.args[:f.n] {
			switch k & 15 {
			case eW, eM:
				if f.mem == 0 {
					size = evexSize(k&0xf0, vl, false)
				}
			case eE:
				if f.mem == 0 {
					size = 4
				}
			case eEq:
				if f.mem == 0 {
					size = 8
				}
			}
		}
		if bc == 1 {
			size = int(f.bcst)
		}
		align := int32(1)
		if f.flags&efAligned != 0 && !p.chance(5) {
			align = int32(size)
		}
		rm = p.memory(size, align, false)
		// No displacement of 8 bits, which EVEX scales.
		rm.long = true
	} else {
		rm = randomOperand{reg: int(rmReg), base: -1, index: -1}
	}
	p.begin()
	p.b = append(p.b, rm.prefix...)
	body, xb, bb, rip := p.encodeRM(reg&7, rm)
	if !mem {
		// EVEX.X extends a register in ModRM.rm.
		xb, bb = rmReg>>4&1, rmReg>>3&1
	}
	r, rr := reg>>3&1, reg>>4&1
	p.b = append(p.b, 0x62, (r^1)<<7|(xb^1)<<6|(bb^1)<<5|(rr^1)<<4|fa.m,
		w<<7|(^vvvv&15)<<3|4|fa.pp, z<<7|ll<<5|bc<<4|(vvvv>>4&1^1)<<3|aaa, fa.code)
	start := len(p.b)
	p.b = append(p.b, body...)
	if imm >= 0 {
		p.b = append(p.b, byte(imm))
	}
	if rip >= 0 {
		le.PutUint32(p.b[start+rip:], uint32(rm.pc-(p.at+uint64(len(p.b)))))
	}
}

// opmaskInst puts a VEX instruction of the opmask registers.
func (p *randomProgram) opmaskInst() {
	vc := randomOpmaskForms[p.rng.IntN(len(randomOpmaskForms))]
	f := vc.f
	l, w := byte(0), byte(0)
	if f.l == l1 {
		l = 1
	}
	if f.w == w1 {
		w = 1
	}
	reg, vvvv := byte(p.rng.IntN(8)), byte(0)
	rm := randomOperand{reg: p.rng.IntN(8), base: -1, index: -1}
	mem, imm := f.mod == 0, -1
	for _, k := range f.args[:f.n] {
		switch k {
		case oKH:
			vvvv = byte(p.rng.IntN(8))
		case oG, oGq:
			reg = byte(p.pick(randomData))
		case oR, oRq:
			rm.reg = p.rng.IntN(16)
		case oKW:
			mem = p.chance(30)
		case oI:
			imm = p.rng.IntN(256)
		}
	}
	if mem {
		rm = p.memory(int(f.mem[0]), 1, false)
	}
	p.begin()
	p.b = append(p.b, rm.prefix...)
	body, xb, bb, rip := p.encodeRM(reg&7, rm)
	p.b = append(p.b, 0xc4, (reg>>3^1)<<7|(xb^1)<<6|(bb^1)<<5|vc.m, w<<7|(^vvvv&15)<<3|l<<2|vc.pp, vc.code)
	start := len(p.b)
	p.b = append(p.b, body...)
	if imm >= 0 {
		p.b = append(p.b, byte(imm))
	}
	if rip >= 0 {
		le.PutUint32(p.b[start+rip:], uint32(rm.pc-(p.at+uint64(len(p.b)))))
	}
	if i, err := Decode(p.b[p.note[len(p.note)-1]-p.at:]); err == nil && (i.Op == x.KORTESTB || i.Op == x.KTESTB ||
		i.Op == x.KORTESTW || i.Op == x.KTESTW || i.Op == x.KORTESTD || i.Op == x.KTESTD || i.Op == x.KORTESTQ || i.Op == x.KTESTQ) {
		// What reads the flags that they set.
		cc := byte(p.rng.IntN(16))
		p.put(nil, false, []byte{0x0f, 0x90 | cc}, none, p.register(1, true, false), nil)
	}
}

// The groups of AVX-512's accesses, computed with AVX2 as on a host
// without AVX-512.
func TestSnippetEVEXGroupsLowered(t *testing.T) {
	withV4(t)
	defer func(was bool) { HostAVX512 = was }(HostAVX512)
	HostAVX512 = false
	for _, s := range evexGroupSnippets {
		t.Run(s.name, func(t *testing.T) { snippet(t, 0, s.code, false, false, s.event) })
	}
}

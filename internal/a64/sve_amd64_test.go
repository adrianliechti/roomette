package a64

import (
	"bytes"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// SVE's translations on x86-64: each class of SVE's encodings that the
// interpreter has, with random fields, runs on random vectors, predicates,
// FFR, NZCV and FPCR, and with addresses at the ends of pages, through the
// translator with the reference for what it leaves and through the
// interpreter alone. The two have to leave the same registers, predicates,
// memory and event.

// sveCases is how many words of each class TestSVEDifferential runs: 1000,
// or ROOMETTE_SVE_CASES.
func sveCases() int {
	if n, err := strconv.Atoi(os.Getenv("ROOMETTE_SVE_CASES")); err == nil && n > 0 {
		return n
	}
	return 1000
}

// sveValue is a random element for a vector of size bytes: a number of
// either precision, one of their edges, a small integer or any bits.
func sveValue(r *rand.Rand, size int) uint64 {
	switch r.IntN(8) {
	case 0, 1:
		if size == 8 {
			return math.Float64bits((r.Float64()*2 - 1) * math.Pow(2, float64(r.IntN(40)-20)))
		}
		return uint64(math.Float32bits(float32((r.Float64()*2 - 1) * math.Pow(2, float64(r.IntN(40)-20)))))
	case 2:
		if size == 8 {
			return []uint64{0, 1 << 63, 0x7ff0000000000000, 0xfff0000000000000, 0x7ff8000000000000, 0x7ff4000000000000,
				1, 0x000fffffffffffff, 0x3ff0000000000000, 0x7fefffffffffffff, 0x43e0000000000000, 0xc3e0000000000000}[r.IntN(12)]
		}
		return []uint64{0, 1 << 31, 0x7f800000, 0xff800000, 0x7fc00000, 0x7fa00000, 1, 0x007fffff, 0x3f800000,
			0x7f7fffff, 0x4f000000, 0xcf000000, 0x4effffff, 0xcf000001}[r.IntN(14)]
	case 3:
		return uint64(r.IntN(33)) - 16
	}
	return r.Uint64()
}

// sveSetup gives a machine random state for an SVE instruction: vectors,
// predicates, FFR, NZCV, FPCR, and general registers that are pointers
// near the ends of the data pages or small numbers.
func sveSetup(r *rand.Rand) func(m *machine) {
	var v [32][16]byte
	for i := range v {
		size := 4 << r.IntN(2)
		for k := 0; k < 16; k += size {
			x := sveValue(r, size)
			for b := range size {
				v[i][k+b] = byte(x >> (8 * b))
			}
		}
	}
	var p [17]uint16
	for i := range p {
		switch r.IntN(6) {
		case 0, 1:
			p[i] = 0xffff
		case 2:
			p[i] = 0
		case 3:
			p[i] = 1<<r.IntN(17) - 1
		default:
			p[i] = uint16(r.Uint32())
		}
	}
	var x [31]uint64
	for g := range x {
		switch r.IntN(5) {
		case 0:
			x[g] = uint64(r.IntN(40))
		case 1:
			x[g] = uint64(r.IntN(8)) << 60 >> r.IntN(64)
		case 2: // at the ends of the integers, for WHILE*
			x[g] = []uint64{math.MaxInt32, math.MaxUint32, math.MaxInt64, math.MaxUint64}[r.IntN(4)] - uint64(r.IntN(3))
		default:
			// Pointers at the ends of the data pages: read-write,
			// read-only and none.
			x[g] = dataVA + uint64(r.IntN(4))<<12 + uint64(r.IntN(64)) - 32
		}
	}
	nzcv := uint32(r.IntN(16)) << 28
	fpcr := uint32(0)
	if r.IntN(8) == 0 {
		// Rounding, flushing and the default NaN, and AH, FIZ and NEP.
		fpcr = []uint32{1 << 24, 1 << 25, 1 << 22, 2 << 22, 3 << 22, 1 << 19, 1 << 1, 1 << 0, 1 << 2}[r.IntN(9)]
	}
	return func(m *machine) {
		regs := m.ram[testRegs:]
		for i := range v {
			copy(regs[RegV+16*i:], v[i][:])
		}
		for i := range p {
			le.PutUint16(regs[RegP+2*i:], p[i])
		}
		for g := range x {
			m.setReg(g, x[g])
		}
		le.PutUint32(regs[RegNZCV:], nzcv)
		le.PutUint32(regs[RegFPCR:], fpcr)
	}
}

// runSVE runs the program of p on both machines from the state that f
// gives, and reports what differs, P0 to P15 and FFR among it.
func runSVE(p *tiers, name string, f func(m *machine)) {
	p.t.Helper()
	for _, m := range []*machine{p.tr, p.in} {
		clear(m.ram[testRegs:][:regsFrame])
		m.setReg(31, stackVA+0x800)
		for _, va := range []uint64{dataVA, dataVA + 0x1000, dataVA + 0x2000} {
			page := m.ram[m.phys(va):][:4096]
			for i := range page {
				page[i] = byte(i*7 + int(va>>12))
			}
		}
		f(m)
	}
	evTr := runTier(p.tr, true, p.isa)
	evIn := runTier(p.in, false, p.isa)
	var diffs []string
	if evTr != evIn {
		diffs = append(diffs, fmt.Sprintf("event %d, interpreter %d", evTr, evIn))
	}
	if a, b := p.tr.ram[testCPU+CPUEvent:][:24], p.in.ram[testCPU+CPUEvent:][:24]; evTr != EvBudget && !bytes.Equal(a, b) {
		diffs = append(diffs, fmt.Sprintf("event record %x, interpreter %x", a, b))
	}
	ra, rb := p.tr.ram[testRegs:][:regsFrame], p.in.ram[testRegs:][:regsFrame]
	for g := range 32 {
		if a, b := le.Uint64(ra[8*g:]), le.Uint64(rb[8*g:]); a != b {
			diffs = append(diffs, fmt.Sprintf("x%d %#x, interpreter %#x", g, a, b))
		}
	}
	for _, w := range []struct {
		name string
		off  int
	}{{"pc", RegPC}, {"nzcv", RegNZCV}, {"fpsr", RegFPSR}, {"pstate", regPSTATE}} {
		if a, b := le.Uint32(ra[w.off:]), le.Uint32(rb[w.off:]); a != b {
			diffs = append(diffs, fmt.Sprintf("%s %#x, interpreter %#x", w.name, a, b))
		}
	}
	for v := range 32 {
		if a, b := ra[RegV+16*v:][:16], rb[RegV+16*v:][:16]; !bytes.Equal(a, b) {
			diffs = append(diffs, fmt.Sprintf("z%d %x, interpreter %x", v, a, b))
		}
	}
	for i := range 17 {
		if a, b := le.Uint16(ra[RegP+2*i:]), le.Uint16(rb[RegP+2*i:]); a != b {
			diffs = append(diffs, fmt.Sprintf("p%d %#04x, interpreter %#04x", i, a, b))
		}
	}
	for _, va := range []uint64{dataVA, dataVA + 0x1000, stackVA} {
		if a, b := p.tr.ram[p.tr.phys(va):][:4096], p.in.ram[p.in.phys(va):][:4096]; !bytes.Equal(a, b) {
			diffs = append(diffs, fmt.Sprintf("memory at %#x differs", va))
		}
	}
	if len(diffs) != 0 {
		p.t.Errorf("%s (%08x): %v", name, p.code, diffs)
	}
}

// sveClasses are the classes of sveForms: a word of one is value with any
// bits outside mask.
func sveClasses() (classes []sveForm) {
	for g, forms := range sveForms {
		for _, f := range forms {
			if f.mask == 0 {
				f.mask, f.value = 0xff000000, uint32(g>>1)<<29|0x04000000|uint32(g&1)<<24
			}
			classes = append(classes, f)
		}
	}
	return classes
}

func TestSVEDifferential(t *testing.T) {
	p := newTiers(t)
	r := rand.New(rand.NewPCG(5, 6))
	cases := sveCases()
	for _, c := range sveClasses() {
		translated := 0
		for range cases {
			inst := c.value | r.Uint32()&^c.mask
			if r.IntN(2) == 0 { // the governing predicate among P0 to P7, as most have it
				inst &^= 1 << 13
			}
			p.load(inst, svc)
			left := p.left()
			runSVE(p, fmt.Sprintf("class %08x", c.value), sveSetup(r))
			if p.left() == left {
				translated++
			}
			if t.Failed() && testing.Short() {
				return
			}
		}
		name := runtime.FuncForPC(reflect.ValueOf(c.run).Pointer()).Name()
		t.Logf("%08x %s: %d of %d in translated code", c.value, name[strings.LastIndexByte(name, '.')+1:], translated, cases)
	}
}

// TestSVEWithoutBMI2 runs WHILE* and the unpacks of predicates, which use
// PDEP and BZHI where the host has them, as for a host without.
func TestSVEWithoutBMI2(t *testing.T) {
	defer func(was bool) { hostBMI2 = was }(hostBMI2)
	hostBMI2 = false
	p := newTiers(t)
	r := rand.New(rand.NewPCG(11, 12))
	for _, c := range []struct{ mask, value uint32 }{
		{0xff20e000, 0x25200000}, // WHILE*
		{0xff3ee000, 0x05304000}, // PUNPKLO, PUNPKHI
	} {
		for range sveCases() {
			p.load(c.value|r.Uint32()&^c.mask, svc)
			runSVE(p, "without BMI2", sveSetup(r))
			if t.Failed() && testing.Short() {
				return
			}
		}
	}
}

// TestSVEMemory runs the loads and stores that the translator has, from
// bases at the ends of pages that may be read and written, read or
// neither, with small indexes: in one page, across two, partly or wholly
// in one that faults, with any predicate.
func TestSVEMemory(t *testing.T) { sveMemory(t) }

// TestSVEMemoryWithoutAVX512 is TestSVEMemory where the host has no masked
// loads and stores.
func TestSVEMemoryWithoutAVX512(t *testing.T) {
	defer func(was bool) { hostAVX512 = was }(hostAVX512)
	hostAVX512 = false
	sveMemory(t)
}

func sveMemory(t *testing.T) {
	p := newTiers(t)
	r := rand.New(rand.NewPCG(7, 8))
	forms := []struct {
		mask, value uint32
		name        string
	}{
		{0xfe00e000, 0xa4004000, "LD1 of scalar plus scalar"},
		{0xfe00e000, 0xa4006000, "LDFF1 of scalar plus scalar"},
		{0xfe10e000, 0xa400a000, "LD1 of scalar plus immediate"},
		{0xfe10e000, 0xa410a000, "LDNF1"},
		{0xfe408000, 0x84408000, "LD1R"},
		{0xffc0e010, 0x85800000, "LDR of a predicate"},
		{0xffc0e000, 0x85804000, "LDR of a vector"},
		{0xfe00e000, 0xe4004000, "ST1 of scalar plus scalar"},
		{0xfe10e000, 0xe400e000, "ST1 of scalar plus immediate"},
		{0xffc0e010, 0xe5800000, "STR of a predicate"},
		{0xffc0e000, 0xe5804000, "STR of a vector"},
	}
	for _, f := range forms {
		translated := 0
		for range sveCases() {
			inst := f.value | r.Uint32()&^f.mask
			if n, _ := sveSpan(inst); n == 0 || inst>>16&31 == 31 && f.mask == 0xfe00e000 {
				continue
			}
			rn, rm := int(inst>>5&31), int(inst>>16&31)
			base := dataVA + uint64(r.IntN(4))<<12 + uint64(r.IntN(48)) - 24
			index := uint64(r.IntN(8))
			setup := sveSetup(r)
			p.load(inst, svc)
			left := p.left()
			runSVE(p, f.name, func(m *machine) {
				setup(m)
				m.setReg(rm, index)
				m.setReg(rn, base) // 31: the stack pointer
			})
			if p.left() == left {
				translated++
			}
			if t.Failed() && testing.Short() {
				return
			}
		}
		t.Logf("%s: %d in translated code", f.name, translated)
	}
}

// TestSVEFlagsDead runs compares whose NZCV the next instructions set
// before anything reads it, which the translator leaves out, among
// others whose NZCV is read.
func TestSVEFlagsDead(t *testing.T) {
	p := newTiers(t)
	r := rand.New(rand.NewPCG(9, 10))
	p.load(
		0x24818011, // cmpgt p1.s, p0/z, z0.s, z1.s: unseen
		0x91000421, // add x1, x1, #1
		0x04a10402, // sub z2.s, z0.s, z1.s
		0x25a11c02, // whilelo p2.s, x0, x1
		0x9a9f07e3, // cset x3, ne
		0x25038003, // cmpeq p3.b, p0/z, z0.b, #3
		0x54000040, // b.eq #8
		0xd2800024, // mov x4, #1
		0x2550c060, // ptest p0, p3.b
		0x9a9f57e5, // cset x5, mi
		svc,
	)
	for range sveCases() {
		runSVE(p, "flags", sveSetup(r))
		if t.Failed() {
			return
		}
	}
}

// TestSVETranslated runs one of most forms that the translator has, with
// operands that keep them in translated code, and none of them may leave
// it.
func TestSVETranslated(t *testing.T) {
	if !hostFMA || !hostPOPCNT {
		t.Skip("the host has no FMA or POPCNT")
	}
	p := newTiers(t)
	code := []uint32{
		0x2518e3e0, // ptrue p0.b
		0x25a20fe1, // whilelo p1.s, wzr, w2
		0x2598e3e2, // ptrue p2.s
		0xa5414060, // ld1w {z0.s}, p0/z, [x3, x1, lsl #2]
		0xa5414081, // ld1w {z1.s}, p0/z, [x4, x1, lsl #2]
		0x65828002, // fmul z2.s, p0/m, z2.s, z0.s
		0x65808022, // fadd z2.s, p0/m, z2.s, z1.s
		0x65a10403, // fmla z3.s, p1/m, z0.s, z1.s
		0x65982024, // fadda s4, p0, s4, z1.s
		0x65802025, // faddv s5, p0, z1.s
		0x04a00006, // add z6.s, z0.s, z0.s
		0x04810426, // sub z6.s, p1/m, z6.s, z1.s
		0x0420bcc7, // movprfx z7, z6
		0x049000c7, // mul z7.s, p0/m, z7.s, z6.s
		0x24828c18, // cmpgt p8.s, p3/z, z0.s, z2.s
		0x05304009, // punpklo p9.h, p0.b
		0x05f238ca, // uunpklo z10.d, z6.s
		0x04c12d4b, // uaddv d11, p3, z10.d
		0x04a0e3ec, // cntw x12
		0x04b0e3ec, // incw x12
		0x04bf502d, // rdvl x13, #1
		0x0421504e, // addvl x14, x1, #2
		0x25b8c00f, // mov z15.s, #0
		0x05a0384f, // mov z15.s, w2
		0x04a14010, // index z16.s, #0, #1
		0x05a16811, // uzp1 z17.s, z0.s, z1.s
		0x05a16012, // zip1 z18.s, z0.s, z1.s
		0x05a1c413, // sel z19.s, p1, z0.s, z1.s
		0x25804004, // mov p4.b, p0.b
		0x2550c020, // ptest p0, p1.b
		0x252c9000, // setffr
		0x2519f005, // rdffr p5.b
		0x25a08826, // cntp x6, p2, p1.s
		0x252c8807, // incp x7, p0.b
		0xe5414061, // st1w {z1.s}, p0, [x3, x1, lsl #2]
		0xe5414481, // st1w {z1.s}, p1, [x4, x1, lsl #2]
		0xa400a0b4, // ld1b {z20.b}, p0/z, [x5]
		0xe400e0b4, // st1b {z20.b}, p0, [x5]
		0xe401e4b4, // st1b {z20.b}, p1, [x5, #1, mul vl]
		0xe4404475, // st1b {z21.s}, p1, [x3, x0]
		0x8540c0b6, // ld1rw {z22.s}, p0/z, [x5]
		0x858040b7, // ldr z23, [x5]
		0xe58044b7, // str z23, [x5, #1, mul vl]
		0xa5416078, // ldff1w {z24.s}, p0/z, [x3, x1, lsl #2]
		0x658da039, // fsqrt z25.s, p0/m, z1.s
		0x6594a01a, // scvtf z26.s, p0/m, z0.s
		0x64a1003b, // fmla z27.s, z1.s, z1.s[0]
		0x05a1a03c, // lastb w28, p0, z1.s
		0x25d8e3ed, // ptrue p13.d
		0x2510402e, // brka p14.b, p0/z, p1.b
		0x2558c001, // pfirst p1.b, p0, p1.b
		0x85c10000, // prfb pldl1keep, p0, [x0, #1, mul vl]
		0x8501c400, // prfw pldl1keep, p1, [x0, x1, lsl #2]
		0x0522303d, // tbl z29.b, {z1.b}, z2.b
		0x05b0303d, // tbl z29.s, {z1.s}, z16.s
		0x0488203e, // smaxv s30, p0, z1.s
		0x04d8203e, // orv d30, p0, z1.d
		0x6586203f, // fmaxv s31, p0, z1.s
		0x65c5203f, // fminnmv d31, p0, z1.d
		0x04c80023, // smax z3.d, p0/m, z3.d, z1.d
		0x04fd9084, // asr z4.d, z4.d, #3
		0x04d00025, // mul z5.d, p0/m, z5.d, z1.d
		0x04d30025, // umulh z5.d, p0/m, z5.d, z1.d
		0x042e94c6, // lsr z6.b, z6.b, #2
		0x04d6a027, // abs z7.d, p0/m, z1.d
		svc,
	}
	p.load(code...)
	runSVE(p, "translated", func(m *machine) {
		regs := m.ram[testRegs:]
		page := m.ram[m.phys(dataVA):][:4096]
		for i := 0; i < len(page); i += 4 { // that FSQRT takes the root of
			le.PutUint32(page[i:], math.Float32bits(1+float32(i)/64))
		}
		for i := range 32 {
			for k := range 4 {
				le.PutUint32(regs[RegV+16*i+4*k:], math.Float32bits(1.5+float32(i+k)))
			}
		}
		m.setReg(0, 0)
		m.setReg(1, 4)
		m.setReg(2, 6)
		m.setReg(3, dataVA)
		m.setReg(4, dataVA+0x100)
		m.setReg(5, dataVA+0x400)
		m.setReg(6, dataVA+0x800)
		m.setReg(7, 0)
	})
	if n := p.left(); n != 0 || p.tr.e.Stats.Why != [4]uint64{} {
		t.Errorf("%d instructions left translated code: %x, %v", n, p.tr.e.Stats.Steps, p.tr.e.Stats.Why)
	}
}

// FABS and FNEG leave a NaN as it is while FPCR.AH is set: translated
// code, which changes the sign alone, leaves them to the reference then.
func TestSVEFabsFnegWithAH(t *testing.T) {
	p := newTiers(t)
	for _, w := range []uint32{0x049ca041, 0x049da041, 0x04dca041, 0x04dda041} { // fabs, fneg z1, p0/m, z2: .s and .d
		p.load(w, svc)
		runSVE(p, fmt.Sprintf("%08x", w), func(m *machine) {
			regs := m.ram[testRegs:]
			le.PutUint16(regs[RegP:], 0xffff)
			le.PutUint64(regs[RegV+2*16:], 0xfff8000000000001)
			le.PutUint64(regs[RegV+2*16+8:], 0x7ff8000000000001)
			if w>>22&3 == 2 {
				le.PutUint32(regs[RegV+2*16:], 0xffc00001)
				le.PutUint32(regs[RegV+2*16+4:], 0x7fc00001)
			}
			le.PutUint32(regs[RegFPCR:], 1<<1) // AH
		})
	}
}

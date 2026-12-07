//go:build arm64 || amd64

package a64

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestOracle runs random instruction words on the interpreter and on a
// reference, and compares what each makes of the same registers and memory.
// The reference is testdata/oracle/runner (runner.c): under the emulator
// that ROOMETTE_ORACLE names, such as qemu-aarch64, or on the processor
// itself where ROOMETTE_ORACLE is "native" on an AArch64 Linux host.
//
// The words come from the encoding groups that have no branches: data
// processing with immediates and with registers, loads and stores,
// floating point and AdvSIMD, and SVE. Every field is random, so they
// include words that are not allocated, which both have to refuse alike.
// ROOMETTE_ORACLE_CASES sets the number of words of each group, and
// ROOMETTE_ORACLE_SEED the seed.
//
// The groups of SVE need a reference that has FEAT_SVE and none of the
// extensions that add instructions to it (SVE2, and SVE's forms of BF16,
// I8MM, F32MM and F64MM), so that it refuses what the interpreter does:
// ROOMETTE_ORACLE_SVE, such as qemu-aarch64 -cpu a64fx. The interpreter
// runs them without BF16; the group svebf16 has SVE's instructions of BF16
// alone, and runs on ROOMETTE_ORACLE. Without ROOMETTE_ORACLE_SVE the other
// groups of SVE are left out.
func TestOracle(t *testing.T) {
	ref := os.Getenv("ROOMETTE_ORACLE")
	if ref == "" {
		t.Skip("ROOMETTE_ORACLE is not set")
	}
	refSVE := os.Getenv("ROOMETTE_ORACLE_SVE")
	n := 4000
	if v, err := strconv.Atoi(os.Getenv("ROOMETTE_ORACLE_CASES")); err == nil && v > 0 {
		n = v
	}
	seed := uint64(1)
	if v, err := strconv.ParseUint(os.Getenv("ROOMETTE_ORACLE_SEED"), 0, 64); err == nil {
		seed = v
	}
	r := rand.New(rand.NewPCG(seed, 0x6f7261636c65))
	var cases, casesSVE []oracleCase
	only := os.Getenv("ROOMETTE_ORACLE_GROUP")
	for _, g := range oracleGroups {
		if only != "" && g.name != only || g.sve && refSVE == "" {
			continue
		}
		for range n {
			if g.sve {
				casesSVE = append(casesSVE, g.make(r))
			} else {
				cases = append(cases, g.make(r))
			}
		}
	}
	want := runOracle(t, ref, cases)
	got := runInterpreter(t, cases, SupportedISA)
	want = append(want, runOracle(t, refSVE, casesSVE)...)
	got = append(got, runInterpreter(t, casesSVE, SupportedISA&^IsaBF16)...)
	cases = append(cases, casesSVE...)
	diffs := map[string][]string{}
	failed, crashed, tagged := 0, 0, 0
	for i := range cases {
		switch {
		case want[i].Sig == oracleCrashed:
			crashed++
			continue
		case want[i].Sig == 0 && got[i].Sig == 11 && got[i].Addr>>56 != 0 && got[i].Addr>>48&0xff == 0:
			// The reference ignores the top byte of the address, as Linux
			// has the processor do, and the interpreter, in no access, does
			// not.
			tagged++
			continue
		}
		if d := oracleDiff(&cases[i], &want[i], &got[i]); d != "" {
			failed++
			key := cases[i].group + " " + oracleKey(cases[i].Word)
			diffs[key] = append(diffs[key], fmt.Sprintf("%#08x %s\n%s", cases[i].Word, disassemble(cases[i].Word), d))
		}
	}
	keys := make([]string, 0, len(diffs))
	for k := range diffs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	shown := 0
	for _, k := range keys {
		if shown < 80 {
			t.Errorf("%s: %d cases, the first:\n%s", k, len(diffs[k]), diffs[k][0])
			shown++
		}
	}
	t.Logf("%d cases, %d differ in %d classes; %d crash the reference, %d have a tagged address", len(cases), failed, len(keys), crashed, tagged)
}

// The layout that runner.c has.
const (
	oracleMagic    = 0x6c636172
	oracleCode     = 0x30000000
	oracleData     = 0x20000000
	oracleDataSize = 8192
	oracleMemory   = 1 // flag: report the data window
)

type oracleIn struct {
	Word, Flags      uint32
	Seed             uint64
	X                [31]uint64
	SP               uint64
	NZCV, FPCR, FPSR uint32
	_                uint32
	V                [32][16]byte
	P                [16]uint16
	FFR              uint16
	_                [7]uint16
}

type oracleOut struct {
	Sig, Code        uint32
	Addr, PC         uint64
	X                [31]uint64
	SP               uint64
	NZCV, FPCR, FPSR uint32
	_                uint32
	V                [32][16]byte
	P                [16]uint16
	FFR              uint16
	_                [7]uint16
	_                uint64
}

type oracleCase struct {
	group string
	oracleIn
}

type oracleResult struct {
	oracleOut
	memory []byte
}

// An oracleGroup makes the cases of one encoding group: a word with the
// bits of mask as in value and the others random, and a state to run it in.
type oracleGroup struct {
	name        string
	mask, value uint32
	pointers    bool // the general registers point into the data window
	skip        func(w uint32) bool
	// sve is a group of SVE, whose reference is ROOMETTE_ORACLE_SVE. Its
	// loads and stores have general registers that are offsets as well
	// as pointers, and vectors of addresses and offsets.
	sve bool
}

var oracleGroups = []oracleGroup{
	{name: "dpimm", mask: 0x1c000000, value: 0x10000000, skip: otherFeature},
	{name: "dpreg", mask: 0x0e000000, value: 0x0a000000, skip: func(w uint32) bool { return pauthWord(w) || otherFeature(w) }},
	{name: "ldst", mask: 0x0a000000, value: 0x08000000, pointers: true, skip: func(w uint32) bool { return pauthWord(w) || tagOrCopyWord(w) }},
	{name: "simd", mask: 0x0e000000, value: 0x0e000000, skip: otherFeature},
	// Scalar floating point and the conversions to and from integers.
	{name: "fp", mask: 0x5f200000, value: 0x1e200000},
	{name: "fp3", mask: 0x5f000000, value: 0x1f000000},
	// SVE, by the top byte of the word: integer arithmetic, permutes and
	// immediates, compares, predicates, multiplies, SVE2 (unallocated
	// here), floating point, and the loads and stores.
	{name: "sve04", mask: 0xff000000, value: 0x04000000, sve: true},
	{name: "sve05", mask: 0xff000000, value: 0x05000000, sve: true},
	{name: "sve24", mask: 0xff000000, value: 0x24000000, sve: true},
	{name: "sve25", mask: 0xff000000, value: 0x25000000, sve: true},
	{name: "sve44", mask: 0xff000000, value: 0x44000000, skip: sve2IndexedMultiply, sve: true},
	{name: "sve45", mask: 0xff000000, value: 0x45000000, sve: true},
	{name: "sve64", mask: 0xff000000, value: 0x64000000, sve: true},
	{name: "sve65", mask: 0xff000000, value: 0x65000000, sve: true},
	{name: "sve84", mask: 0xfe000000, value: 0x84000000, pointers: true, sve: true},
	{name: "svea4", mask: 0xfe000000, value: 0xa4000000, pointers: true, sve: true},
	{name: "svec4", mask: 0xfe000000, value: 0xc4000000, pointers: true, sve: true},
	{name: "svee4", mask: 0xfe000000, value: 0xe4000000, pointers: true, sve: true},
	{name: "svebf16", mask: 0xfe000000, value: 0x64000000, skip: func(w uint32) bool { return !sveBF16Word(w) }},
}

// sveBF16Word says whether w is one of SVE's instructions of BF16: BFCVT,
// BFCVTNT, BFDOT, BFMLALB, BFMLALT and BFMMLA.
func sveBF16Word(w uint32) bool {
	switch {
	case w&0xfeffe000 == 0x648aa000: // BFCVT, BFCVTNT
		return true
	case w&0xffe0fc00 == 0x64608000, w&0xffe0fc00 == 0x64604000: // BFDOT
		return true
	case w&0xffe0f800 == 0x64e08000, w&0xffe0f000 == 0x64e04000: // BFMLALB, BFMLALT
		return true
	case w&0xffe0fc00 == 0x6460e400: // BFMMLA
		return true
	}
	return false
}

// sve2IndexedMultiply says whether w is one of SVE2's multiplies by an
// indexed element (MUL, SQDMULH, SQRDMULH, SQDMULLB, SQDMULLT, SMULLB,
// SMULLT, UMULLB and UMULLT), which qemu-aarch64 8.2 runs without FEAT_SVE2.
func sve2IndexedMultiply(w uint32) bool {
	return w&0xff20c000 == 0x4420c000
}

// firstFaultContiguous says whether w is a contiguous LDFF1 or LDNF1.
func firstFaultContiguous(w uint32) bool {
	return w&0xfe00e000 == 0xa4006000 || w&0xfe10e000 == 0xa410a000
}

// pauthWord says whether w computes or checks a pointer authentication
// code: a reference with real keys gives other codes than the interpreter.
func pauthWord(w uint32) bool {
	switch {
	case w&0xffffc000 == 0xdac10000: // PAC*, AUT*, XPAC*
		return true
	case w&0xffe0fc00 == 0x9ac03000: // PACGA
		return true
	case w&0xff200400 == 0xf8200400: // LDRAA, LDRAB
		return true
	}
	return false
}

// otherFeature says whether w belongs to an extension that the reference
// may have and the interpreter does not: FEAT_MTE's tag arithmetic,
// FEAT_I8MM, and the SM3 and SM4 instructions.
func otherFeature(w uint32) bool {
	switch {
	case w&0xbfc00000 == 0x91800000: // ADDG, SUBG
		return true
	case w&0xdfe0f800 == 0x9ac01000, w&0xdfe0fc00 == 0x9ac00000: // IRG, GMI, SUBP, SUBPS
		return true
	case w&0xdfe0fc00 == 0x4e80a400, w&0xffe0fc00 == 0x4e80ac00: // SMMLA, UMMLA, USMMLA
		return true
	case w&0xbfe0fc00 == 0x0e809c00, w&0xbf40f400 == 0x0f00f000: // USDOT, USDOT and SUDOT by element
		return true
	case w&0xffe00000 == 0xce400000, w&0xffe0f000 == 0xce60c000, w&0xfffffc00 == 0xcec08400: // SM3, SM4
		return true
	}
	return false
}

// tagOrCopyWord says whether w is a load or store of FEAT_MTE's tags or one
// of FEAT_MOPS's copies and sets: the interpreter has neither, and some of
// them crash qemu-aarch64 8.2.
func tagOrCopyWord(w uint32) bool {
	switch {
	case w&0xff200000 == 0xd9200000: // STG, STZG, ST2G, STZ2G, LDG, STGM, LDGM, STZGM
		return true
	case w&0xffc00000 == 0x68800000, w&0xffc00000 == 0x69000000, w&0xffc00000 == 0x69800000: // STGP
		return true
	case w&0x3b200c00 == 0x19000400: // CPY*, SET*
		return true
	}
	return false
}

// oracleAFP says whether the reference keeps FPCR.FIZ, AH and NEP across a
// signal, which qemu-aarch64 8.2 does not.
var oracleAFP = os.Getenv("ROOMETTE_ORACLE_AFP") != ""

func (g *oracleGroup) make(r *rand.Rand) oracleCase {
	c := oracleCase{group: g.name}
	for {
		c.Word = g.value | r.Uint32()&^g.mask
		if g.skip == nil || !g.skip(c.Word) {
			break
		}
	}
	c.Seed = r.Uint64()
	for i := range c.X {
		switch {
		case g.pointers && g.sve && r.IntN(3) == 0:
			c.X[i] = uint64(r.IntN(40))
		case g.pointers:
			c.X[i] = oraclePointer(r, g.sve)
		default:
			c.X[i] = oracleInt(r)
		}
	}
	c.SP = oraclePointer(r, g.sve) &^ 15
	if g.pointers {
		c.Flags = oracleMemory
	}
	c.NZCV = r.Uint32() & 0xf0000000
	if r.IntN(2) == 0 {
		// RMode, FZ, DN, AHP, FZ16 and FEAT_AFP's FIZ, AH and NEP.
		c.FPCR = uint32(r.IntN(4))<<22 | uint32(r.IntN(8))<<24 | uint32(r.IntN(2))<<19
		if oracleAFP {
			c.FPCR |= uint32(r.IntN(8))
		}
	}
	if r.IntN(4) == 0 {
		c.FPSR = r.Uint32() & 0x0800009f
	}
	for i := range c.V {
		switch {
		case g.pointers && g.sve && r.IntN(2) == 0:
			c.V[i] = oracleAddresses(r)
		case g.pointers && g.sve:
			// Doublewords without a top byte, which the reference ignores
			// in an address and the interpreter does not.
			c.V[i] = oracleVector(r)
			c.V[i][7], c.V[i][15] = 0, 0
		default:
			c.V[i] = oracleVector(r)
		}
	}
	for i := range c.P {
		c.P[i] = oraclePredicate(r)
	}
	c.FFR = oraclePredicate(r)
	if g.sve && firstFaultContiguous(c.Word) {
		// qemu-aarch64 8.2 loads nothing unless the first active element
		// has its bit in the first byte of the predicate, and LDNF1 faults
		// where that element crosses into a page that it may not read.
		c.P[c.Word>>10&7] |= 1
		if n := c.Word >> 5 & 31; c.Word&0xfe10e000 == 0xa410a000 && n != 31 {
			c.X[n] &^= 7
		}
	}
	return c
}

// oraclePointer is an address in the data window, often near the page
// boundary in its middle, and in the groups of SVE near its end.
func oraclePointer(r *rand.Rand, sve bool) uint64 {
	switch r.IntN(4) {
	case 0:
		return oracleData + 0x1000 - uint64(r.IntN(64))
	case 1:
		return oracleData + uint64(r.IntN(oracleDataSize/16))*16
	case 2:
		if sve {
			return oracleData + oracleDataSize - uint64(r.IntN(128))
		}
	}
	return oracleData + 0x400 + uint64(r.IntN(oracleDataSize-0x800))
}

// oraclePredicate is a predicate register: random bits, all ones, or the
// first elements of one size.
func oraclePredicate(r *rand.Rand) uint16 {
	switch r.IntN(4) {
	case 0:
		return uint16(r.Uint32())
	case 1:
		return 0xffff
	}
	size := 1 << r.IntN(4)
	var p uint16
	for e := range r.IntN(16/size) + 1 {
		p |= 1 << (e * size)
	}
	return p
}

// oracleAddresses is a vector for the gathers and scatters: elements of 32
// or 64 bits that are addresses in the data window or small offsets.
func oracleAddresses(r *rand.Rand) (v [16]byte) {
	size := 4 << r.IntN(2)
	for lane := 0; lane < 16; lane += size {
		var x uint64
		switch r.IntN(4) {
		case 0:
			x = uint64(r.IntN(64))
		case 1:
			x = uint64(-r.IntN(64))
		default:
			x = oraclePointer(r, true)
		}
		for b := range size {
			v[lane+b] = byte(x >> (8 * b))
		}
	}
	return
}

func oracleInt(r *rand.Rand) uint64 {
	switch r.IntN(8) {
	case 0:
		return []uint64{0, 1, ^uint64(0), 1 << 63, 1<<63 - 1, 1 << 31, 1<<31 - 1, 0xffffffff, 0x80000000ffffffff}[r.IntN(9)]
	case 1:
		return uint64(r.IntN(64))
	case 2:
		return uint64(r.Uint32())
	case 3:
		return uint64(int64(int32(r.Uint32())))
	case 4:
		return 1<<r.IntN(64) + uint64(r.IntN(3)) - 1
	}
	return r.Uint64()
}

// oracleVector is a V register: random bytes, or lanes of one size with
// values at the edges of the floating-point formats and of the integers.
func oracleVector(r *rand.Rand) (v [16]byte) {
	if r.IntN(3) == 0 {
		for i := range v {
			v[i] = byte(r.Uint32())
		}
		return
	}
	size := []int{1, 2, 4, 8}[r.IntN(4)]
	for lane := 0; lane < 16; lane += size {
		var x uint64
		switch {
		case size >= 2 && r.IntN(2) == 0:
			edges := fpEdges[size]
			x = edges[r.IntN(len(edges))] ^ uint64(r.IntN(2))<<(8*size-1)
		default:
			x = oracleInt(r)
		}
		for b := range size {
			v[lane+b] = byte(x >> (8 * b))
		}
	}
	return
}

// oracleCrashed is the signal of a case that the reference crashed on.
const oracleCrashed = 1 << 31

// runOracle runs the cases on the reference. Where the reference crashes
// (qemu-aarch64 8.2 aborts on a store whose element crosses into a page
// that it may not write, after an element that it may), it finds the first
// case that crashes it, the end of the shortest run of cases that does, and
// runs the cases again with a NOP in its place and its result's signal
// oracleCrashed. Each case keeps its place, which its PC is.
func runOracle(t *testing.T, ref string, cases []oracleCase) []oracleResult {
	if len(cases) == 0 {
		return nil
	}
	out, ok := runReference(t, ref, cases)
	if !ok {
		good, bad := 0, len(cases)
		for bad-good > 1 {
			m := (good + bad) / 2
			if _, ok := runReference(t, ref, cases[:m]); ok {
				good = m
			} else {
				bad = m
			}
		}
		cases = slices.Clone(cases)
		cases[good].Word = 0xd503201f
		results := runOracle(t, ref, cases)
		results[good] = oracleResult{oracleOut: oracleOut{Sig: oracleCrashed}}
		return results
	}
	results := make([]oracleResult, len(cases))
	rd := bytes.NewReader(out)
	for i := range cases {
		if err := binary.Read(rd, binary.LittleEndian, &results[i].oracleOut); err != nil {
			t.Fatalf("result %d: %v", i, err)
		}
		if cases[i].Flags&oracleMemory != 0 {
			results[i].memory = make([]byte, oracleDataSize)
			if _, err := rd.Read(results[i].memory); err != nil {
				t.Fatalf("memory %d: %v", i, err)
			}
		}
	}
	return results
}

// runReference runs the cases on the reference and returns its output, or
// false if the reference crashed.
func runReference(t *testing.T, ref string, cases []oracleCase) ([]byte, bool) {
	var in bytes.Buffer
	binary.Write(&in, binary.LittleEndian, [2]uint32{oracleMagic, uint32(len(cases))})
	for i := range cases {
		binary.Write(&in, binary.LittleEndian, &cases[i].oracleIn)
	}
	runner := filepath.Join("testdata", "oracle", "runner")
	var cmd *exec.Cmd
	if ref == "native" {
		if runtime.GOARCH != "arm64" || runtime.GOOS != "linux" {
			t.Skip("native needs an AArch64 Linux host")
		}
		cmd = exec.Command(runner)
	} else {
		args := strings.Fields(ref)
		cmd = exec.Command(args[0], append(args[1:], runner)...)
	}
	cmd.Stdin = &in
	var errs bytes.Buffer
	cmd.Stderr = &errs
	out, err := cmd.Output()
	if err, ok := err.(*exec.ExitError); ok && err.ExitCode() == -1 {
		return nil, false
	}
	if err != nil {
		t.Fatalf("%v: %v %s", cmd, err, errs.String())
	}
	return out, true
}

// oracleFill gives the data window the contents that runner.c gives it.
func oracleFill(b []byte, seed uint64) {
	for i := 0; i < len(b); i += 8 {
		seed += 0x9e3779b97f4a7c15
		z := seed
		z = (z ^ z>>30) * 0xbf58476d1ce4e5b9
		z = (z ^ z>>27) * 0x94d049bb133111eb
		binary.LittleEndian.PutUint64(b[i:], z^z>>31)
	}
}

// runInterpreter runs the cases on the interpreter, and gives the results in
// the reference's terms: the signal that Linux would have sent for each
// event of the interpreter.
func runInterpreter(t *testing.T, cases []oracleCase, isa uint64) []oracleResult {
	if len(cases) == 0 {
		return nil
	}
	m := newMachine(t)
	for _, va := range []uint64{codeVA, dataVA, stackVA} {
		le.PutUint64(m.ram[m.pteAt(va):], 0) // which the runner does not map
	}
	for va := uint64(oracleCode); va < oracleCode+16*uint64(len(cases)); va += 4096 {
		m.mapPage(va, pteR|pteX)
	}
	m.mapPage(oracleData, pteR|pteW|pteD)
	m.mapPage(oracleData+4096, pteR|pteW|pteD)
	m.e.SetPGD(testPGD)
	for i := range cases {
		at := oracleCode + 16*uint64(i)
		for k, w := range []uint32{cases[i].Word, 0xd4200000, 0xd4200020, 0xd4200020} {
			le.PutUint32(m.ram[m.phys(at+4*uint64(k)):], w)
		}
	}
	ip := NewInterpreter(m.ram, nil)
	ip.SetISA(isa)
	cpu := m.ram[testCPU:]
	regs := m.ram[testRegs:]
	data := [2][]byte{m.ram[m.phys(oracleData):][:4096], m.ram[m.phys(oracleData+4096):][:4096]}
	results := make([]oracleResult, len(cases))
	for i := range cases {
		c := &cases[i].oracleIn
		var window [oracleDataSize]byte
		oracleFill(window[:], c.Seed)
		copy(data[0], window[:4096])
		copy(data[1], window[4096:])
		for g, x := range c.X {
			le.PutUint64(regs[8*g:], x)
		}
		pc := oracleCode + 16*uint64(i)
		le.PutUint64(regs[RegSP:], c.SP)
		le.PutUint64(regs[RegPC:], pc)
		le.PutUint32(regs[RegNZCV:], c.NZCV)
		le.PutUint32(regs[RegFPCR:], c.FPCR)
		le.PutUint32(regs[RegFPSR:], c.FPSR)
		le.PutUint32(regs[regPSTATE:], 0)
		for v := range c.V {
			copy(regs[RegV+16*v:], c.V[v][:])
		}
		for p := range c.P {
			le.PutUint16(regs[RegP+2*p:], c.P[p])
		}
		le.PutUint16(regs[RegFFR:], c.FFR)
		le.PutUint64(cpu[CPUBudget:], 1)
		ip.ClearReservation()
		ev := ip.Run(testCPU, testRegs, 1)
		o := &results[i]
		switch ev {
		case EvBudget:
		case evIllegal:
			o.Sig, o.Code, o.Addr = 4, 1, pc
		case evFault:
			o.Sig, o.Addr = 11, le.Uint64(cpu[48:])
		case evMisaligned:
			o.Sig, o.Addr = 7, le.Uint64(cpu[48:])
		case evBreakpoint:
			o.Sig = 5
		default:
			o.Sig = 1000 + uint32(ev)
		}
		for g := range o.X {
			o.X[g] = le.Uint64(regs[8*g:])
		}
		o.SP = le.Uint64(regs[RegSP:])
		o.PC = le.Uint64(regs[RegPC:])
		o.NZCV = le.Uint32(regs[RegNZCV:])
		o.FPCR = le.Uint32(regs[RegFPCR:])
		o.FPSR = le.Uint32(regs[RegFPSR:])
		for v := range o.V {
			copy(o.V[v][:], regs[RegV+16*v:])
		}
		for p := range o.P {
			o.P[p] = le.Uint16(regs[RegP+2*p:])
		}
		o.FFR = le.Uint16(regs[RegFFR:])
		if c.Flags&oracleMemory != 0 {
			o.memory = append(append([]byte(nil), data[0]...), data[1]...)
		}
	}
	return results
}

// oracleDiff describes how the interpreter's result differs from the
// reference's, or is empty.
func oracleDiff(c *oracleCase, want, got *oracleResult) string {
	var b strings.Builder
	if want.Sig != got.Sig {
		fmt.Fprintf(&b, "  signal %d (code %d, addr %#x), interpreter %d (addr %#x)\n", want.Sig, want.Code, want.Addr, got.Sig, got.Addr)
		return b.String()
	}
	if want.Sig != 0 {
		// Nothing changed; a fault is in the same page, if it is at an
		// address that qemu-aarch64 has room for, in 47 bits. It reports
		// others as it likes: without their top byte, or as 0.
		if want.Sig == 11 && got.Addr < 1<<47 && want.Addr>>12 != got.Addr>>12 {
			fmt.Fprintf(&b, "  fault at %#x, interpreter %#x\n", want.Addr, got.Addr)
		}
		if want.Sig == 7 && want.Addr != got.Addr {
			fmt.Fprintf(&b, "  alignment fault at %#x, interpreter %#x\n", want.Addr, got.Addr)
		}
		return b.String()
	}
	for g := range want.X {
		if want.X[g] != got.X[g] {
			fmt.Fprintf(&b, "  x%d in %#x: %#x, interpreter %#x\n", g, c.X[g], want.X[g], got.X[g])
		}
	}
	row := func(name string, in, w, g uint64) {
		if w != g {
			fmt.Fprintf(&b, "  %s in %#x: %#x, interpreter %#x\n", name, in, w, g)
		}
	}
	row("sp", c.SP, want.SP, got.SP)
	row("pc", oracleCode, want.PC, got.PC)
	row("nzcv", uint64(c.NZCV), uint64(want.NZCV), uint64(got.NZCV))
	row("fpcr", uint64(c.FPCR), uint64(want.FPCR), uint64(got.FPCR))
	row("fpsr", uint64(c.FPSR), uint64(want.FPSR), uint64(got.FPSR))
	for v := range want.V {
		if want.V[v] != got.V[v] {
			fmt.Fprintf(&b, "  v%d in %x\n      %x\n      %x interpreter\n", v, c.V[v], want.V[v], got.V[v])
		}
	}
	for p := range want.P {
		row(fmt.Sprintf("p%d", p), uint64(c.P[p]), uint64(want.P[p]), uint64(got.P[p]))
	}
	row("ffr", uint64(c.FFR), uint64(want.FFR), uint64(got.FFR))
	if !bytes.Equal(want.memory, got.memory) {
		for i := range want.memory {
			if want.memory[i] != got.memory[i] {
				end := min(i+16, len(want.memory))
				fmt.Fprintf(&b, "  memory at %#x: %x, interpreter %x\n", oracleData+i, want.memory[i:end], got.memory[i:end])
				break
			}
		}
	}
	if b.Len() != 0 {
		fmt.Fprintf(&b, "  fpcr %#x nzcv %#x\n", c.FPCR, c.NZCV)
	}
	return b.String()
}

// oracleKey groups the words of a class: the word without its register
// fields and the immediates that are most often in them.
func oracleKey(w uint32) string {
	switch {
	case w&0x1e000000 == 0x04000000: // SVE
		return fmt.Sprintf("%08x", w&0xffe0e000)
	case w&0x0e000000 == 0x0e000000: // floating point and AdvSIMD
		return fmt.Sprintf("%08x", w&^0x1f&^(0x1f<<5)&^(0x1f<<16)&^(1<<30))
	case w&0x0a000000 == 0x08000000: // loads and stores
		return fmt.Sprintf("%08x", w&0xffc00c00&^(0x1ff<<12))
	}
	return fmt.Sprintf("%08x", w&0xffe0fc00)
}

// disassemble shows the word as objdump does, where ROOMETTE_OBJDUMP names
// an objdump for AArch64.
func disassemble(w uint32) string {
	tool := os.Getenv("ROOMETTE_OBJDUMP")
	if tool == "" {
		return ""
	}
	f, err := os.CreateTemp("", "word")
	if err != nil {
		return ""
	}
	defer os.Remove(f.Name())
	binary.Write(f, binary.LittleEndian, w)
	f.Close()
	out, err := exec.Command(tool, "-D", "-b", "binary", "-m", "aarch64", f.Name()).Output()
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	last := lines[len(lines)-1]
	if i := strings.Index(last, "\t"); i >= 0 {
		if j := strings.Index(last[i+1:], "\t"); j >= 0 {
			return strings.Join(strings.Fields(last[i+1+j+1:]), " ")
		}
	}
	return ""
}

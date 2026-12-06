//go:build js

package wasm

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"testing"

	"github.com/adrianliechti/roomette/internal/mmu"
	"github.com/adrianliechti/roomette/internal/x64"
)

// The cases of internal/x64's oracle of AVX-512 that an Intel Xeon
// recorded the hashes of (../testdata/evex_xeon.gz), translated: each is
// one instruction with random registers, opmasks and MXCSR, near the ends
// of pages that may be written, one that may only be read and one that is
// not there. The cases themselves are a file that TestEVEXCases writes,
// with the seed and the count of the record:
//
//	ROOMETTE_EVEX_CASES=/tmp/evex.cases ROOMETTE_EVEX_SEED=21 ROOMETTE_EVEX_COUNT=10000 go test -run TestEVEXCases ./internal/x64
//
// and WT_EVEX_CASES=/tmp/evex.cases runs them here.

// Where the cases have their code and data, as evexprobe.c maps them.
const (
	evexCode     = 0x40000000
	evexData     = 0x50000000
	evexCaseSize = 2264
)

// evexSpecials and evexFill fill the data as evexprobe.c does.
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

// evexCaseImage is the image of case c, its instruction and UD2 after it,
// and where it has the pages that may be written.
func evexCaseImage(c []byte) ([]byte, [2]uint64) {
	m := newXMachine()
	m.MapPage(evexCode, mmu.R|mmu.X)
	m.MapPage(evexData, mmu.R|mmu.W|mmu.D)
	m.MapPage(evexData+0x1000, mmu.R|mmu.W|mmu.D)
	m.MapPage(evexData+0x2000, mmu.R)
	code := append(bytes.Clone(c[1:1+c[0]]), 0x0f, 0x0b)
	copy(m.RAM[m.Phys(evexCode):], code)
	var both [8192]byte
	evexFill(both[:], le.Uint32(c[20:]))
	copy(m.RAM[m.Phys(evexData):][:4096], both[:4096])
	copy(m.RAM[m.Phys(evexData+0x1000):][:4096], both[4096:])
	evexFill(m.RAM[m.Phys(evexData+0x2000):][:4096], 0)
	regs := m.RAM[xtRegs:]
	copy(regs, c[24:][:128])
	le.PutUint64(regs[xrRIP:], evexCode)
	le.PutUint64(regs[xrFlags:], 0x202)
	le.PutUint64(regs[xrXCR0:], 0xe7)
	le.PutUint32(regs[284:], le.Uint32(c[16:]))
	copy(regs[x64.FrameK:][:64], c[152:])
	for k := range 32 {
		copy(regs[ymmOff(k):][:64], c[216+64*k:])
	}
	return m.RAM, [2]uint64{m.Phys(evexData), m.Phys(evexData + 0x1000)}
}

// evexRecord is what evexprobe.c records of a case that ran to mem.
func evexRecord(mem []byte, data [2]uint64) []byte {
	out := make([]byte, evexCaseSize+8)
	sig, addr := uint32(0xff), uint64(0)
	// The events of a fault, an illegal instruction, an exception of
	// floating point and a general protection fault (internal/x64).
	switch le.Uint32(mem[xtCPU+40:]) {
	case 3:
		sig = 4
	case 2:
		sig, addr = 11, le.Uint64(mem[xtCPU+48:])
	case 8:
		sig = 11
	case 7:
		sig, addr = 8, uint64(uint32(le.Uint64(mem[xtCPU+56:])))
	}
	regs := mem[xtRegs:]
	le.PutUint32(out[0:], sig)
	le.PutUint32(out[4:], uint32(le.Uint64(regs[xrRIP:])-evexCode))
	le.PutUint64(out[8:], addr)
	le.PutUint32(out[16:], le.Uint32(regs[284:]))
	le.PutUint32(out[20:], uint32(le.Uint64(regs[xrFlags:])&xArith))
	copy(out[24:], regs[:128])
	copy(out[152:], regs[x64.FrameK:][:64])
	for k := range 32 {
		copy(out[216+64*k:], regs[ymmOff(k):][:64])
	}
	h := fnv.New64a()
	h.Write(mem[data[0]:][:4096])
	h.Write(mem[data[1]:][:4096])
	le.PutUint64(out[evexCaseSize:], h.Sum64())
	return out
}

// TestWasmEVEXGolden runs the cases translated, and compares them with the
// interpreter and with what the Xeon recorded.
func TestWasmEVEXGolden(t *testing.T) {
	file := os.Getenv("WT_EVEX_CASES")
	if file == "" {
		t.Skip("WT_EVEX_CASES names the file of the cases")
	}
	cases, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../testdata/evex_xeon.gz")
	if err != nil {
		t.Fatal(err)
	}
	z, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(z)
	if err != nil || len(b) < 12 {
		t.Fatal("evex_xeon.gz", err)
	}
	count := int(le.Uint32(b[8:]))
	hashes := b[12:]
	if len(hashes) != 4*count || len(cases) != count*evexCaseSize {
		t.Fatalf("%d cases and %d hashes, of seed %d: write the cases with ROOMETTE_EVEX_SEED=%d ROOMETTE_EVEX_COUNT=%d",
			len(cases)/evexCaseSize, len(hashes)/4, le.Uint64(b), le.Uint64(b), count)
	}
	withV4(t)
	total, interpreted := xtTotal, xtInterpreted
	differ := 0
	for k := range count {
		c := cases[k*evexCaseSize:][:evexCaseSize]
		image, data := evexCaseImage(c)
		name := fmt.Sprintf("case %d % x", k, c[1:1+c[0]])
		g := xcompare(t, name, image, 1<<20)
		if t.Failed() {
			return
		}
		h := fnv.New32a()
		rec := evexRecord(g.Memory(), data)
		h.Write(rec)
		if h.Sum32() != le.Uint32(hashes[4*k:]) {
			if differ++; differ <= 20 {
				t.Logf("%s: not as the Xeon (signal %d at %d, address %#x, MXCSR %#x)", name, le.Uint32(rec), le.Uint32(rec[4:]), le.Uint64(rec[8:]), le.Uint32(rec[16:]))
			}
		}
	}
	t.Logf("%d cases, %d instructions, %d of them translated", count, xtTotal-total, xtTotal-total-(xtInterpreted-interpreted))
	if differ != 0 {
		t.Errorf("%d cases not as the Xeon", differ)
	}
}

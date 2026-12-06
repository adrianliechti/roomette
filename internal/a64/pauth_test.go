//go:build arm64 || amd64

package a64

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// What Linux on an Apple M4 (Docker's virtual machine, kernel 7.0) computes
// for XPACI, XPACD and XPACLRI: Strip does not depend on the keys. It shows
// where Linux has the top byte ignored: in data pointers, and in code
// pointers whose bit 55 is 0.
var linuxStrip = []struct{ ptr, xpaci, xpacd uint64 }{
	{0x0000aaaabbbbcccc, 0x0000aaaabbbbcccc, 0x0000aaaabbbbcccc},
	{0x00ff000012345678, 0xffff000012345678, 0x00ff000012345678},
	{0x0080000012345678, 0xffff000012345678, 0x00ff000012345678},
	{0xff00000012345678, 0xff00000012345678, 0xff00000012345678},
	{0x1234567812345678, 0x1200567812345678, 0x1200567812345678},
	{0xff80000012345678, 0xffff000012345678, 0xffff000012345678},
	{0x00ffaaaabbbbcccc, 0xffffaaaabbbbcccc, 0x00ffaaaabbbbcccc},
	{0xffffaaaabbbbcccc, 0xffffaaaabbbbcccc, 0xffffaaaabbbbcccc},
	{0x7f7f7f7f7f7f7f7f, 0x7f007f7f7f7f7f7f, 0x7f007f7f7f7f7f7f},
	{0x8080808080808080, 0xffff808080808080, 0x80ff808080808080},
}

func TestPAuthStripLinux(t *testing.T) {
	m := newMachine(t)
	m.e.SetPGD(testPGD)
	ref := NewInterpreter(m.ram, nil)
	// xpaci x0; xpacd x1; xpaclri
	m.code(codeVA, 0xdac143e0, 0xdac147e1, 0xd50320ff, svc)
	for _, c := range linuxStrip {
		m.setReg(0, c.ptr)
		m.setReg(1, c.ptr)
		m.setReg(30, c.ptr)
		le.PutUint64(m.ram[testRegs+RegPC:], codeVA)
		le.PutUint64(m.ram[testCPU+CPUBudget:], 10)
		if ev := ref.Run(testCPU, testRegs, 10); ev != EvSyscall {
			t.Fatalf("event %d", ev)
		}
		if m.reg(0) != c.xpaci || m.reg(1) != c.xpacd || m.reg(30) != c.xpaci {
			t.Errorf("%#x: xpaci %#x, xpacd %#x, xpaclri %#x; Linux has %#x, %#x", c.ptr, m.reg(0), m.reg(1), m.reg(30), c.xpaci, c.xpacd)
		}
	}
}

// The pseudocode of the Arm ARM with a code of zero, worked out by hand.
func TestPAuthPseudocode(t *testing.T) {
	for _, c := range []struct {
		name      string
		got, want uint64
	}{
		{"pacda canonical", addPAC(0x0000aaaabbbbcccc, true), 0x0000aaaabbbbcccc},
		{"pacda tagged", addPAC(0x5a00aaaabbbbcccc, true), 0x5a00aaaabbbbcccc},
		{"pacia tagged", addPAC(0x5a00aaaabbbbcccc, false), 0x5a00aaaabbbbcccc},
		{"pacda upper", addPAC(0xffff000012345678, true), 0xff80000012345678},
		{"pacia upper", addPAC(0xffff000012345678, false), 0x0080000012345678},
		{"pacda bad", addPAC(0x0012000000001000, true), 0x0040000000001000},
		{"pacia bad upper", addPAC(0x0080000000001000, false), 0x4080000000001000},
		{"autda bad, key a", auth(0x0040000000001000, true, false), 0x0020000000001000},
		{"autdb bad, key b", auth(0x0040000000001000, true, true), 0x0040000000001000},
		{"autia bad upper", auth(0x4080000000001000, false, false), 0xbfff000000001000},
		{"autib bad upper", auth(0x4080000000001000, false, true), 0xdfff000000001000},
		{"autia upper", auth(0x0080000012345678, false, false), 0xffff000012345678},
		{"autda upper", auth(0xff80000012345678, true, false), 0xffff000012345678},
		{"autda tagged", auth(0x5a00aaaabbbbcccc, true, false), 0x5a00aaaabbbbcccc},
		{"autia tagged code", auth(0x5a00aaaabbbbcccc, false, true), 0x5a00aaaabbbbcccc},
	} {
		if c.got != c.want {
			t.Errorf("%s: %#x, want %#x", c.name, c.got, c.want)
		}
	}
	r := rand.New(rand.NewPCG(15, 16))
	for range 100000 {
		p := randomPointer(r)
		for _, data := range []bool{false, true} {
			for _, keyB := range []bool{false, true} {
				signed := addPAC(p, data)
				back := auth(signed, data, keyB)
				// A canonical pointer comes back as it was, any
				// other with the error code of its key.
				top, code := uint(53), uint64(1)
				if !pacTBI(p, data) {
					top = 61
				}
				if keyB {
					code = 2
				}
				canonical := strip(p, data) == p
				switch {
				case canonical && back != p:
					t.Fatalf("%#x: %#x authenticates as %#x", p, signed, back)
				case !canonical && back>>top&3 != code:
					t.Fatalf("%#x: %#x authenticates as %#x, without the error code", p, signed, back)
				}
				// Linux reports bits 54 to 48 as the field of both
				// keys (NT_ARM_PAC_MASK) for the pointers of user
				// code, which have bit 55 clear.
				const mask = 0x007f000000000000
				if p>>55&1 == 0 {
					if signed&^mask != p&^mask || strip(p, data) != p&^mask {
						t.Fatalf("%#x: %#x and %#x change more than the field of Linux's mask", p, signed, strip(p, data))
					}
				}
			}
		}
	}
}

// What Linux on an Apple M4 (LSE2, SCTLR_EL1.nAA clear) does with an
// exclusive, ordered or atomic access at each offset from 0 to 17 bytes
// past an address aligned to 64: '.' works, 'F' takes an alignment fault.
var linuxLSE2 = []struct {
	name   string
	code   []uint32
	native string
}{
	{"ldxr x", []uint32{0xc85f7c22}, ".........FFFFFFF.."},
	{"ldxr w", []uint32{0x885f7c22}, ".............FFF.."},
	{"ldxrh", []uint32{0x485f7c22}, "...............F.."},
	{"ldxp w", []uint32{0x887f1022}, ".........FFFFFFF.."},
	{"ldxp x", []uint32{0xc87f1022}, ".FFFFFFFFFFFFFFF.F"},
	{"ldxr stxr x", []uint32{0xc85f7c22, 0xc8037c22}, ".........FFFFFFF.."},
	{"ldar x", []uint32{0xc8dffc22}, ".........FFFFFFF.."},
	{"ldapr x", []uint32{0xf8bfc022}, ".........FFFFFFF.."},
	{"stlr w", []uint32{0x889ffc24}, ".............FFF.."},
	{"ldadd x", []uint32{0xf8240022}, ".........FFFFFFF.."},
	{"cas w", []uint32{0x88a47c22}, ".............FFF.."},
	{"casp w", []uint32{0x08247c26}, ".........FFFFFFF.."},
	{"ldapur x", []uint32{0xd9400022}, ".........FFFFFFF.."},
	{"stlurh", []uint32{0x59000024}, "...............F.."},
}

func TestLSE2Linux(t *testing.T) {
	m := newMachine(t)
	m.e.SetPGD(testPGD)
	ref := NewInterpreter(m.ram, nil)
	for _, c := range linuxLSE2 {
		m.code(codeVA, append(c.code, svc)...)
		got := ""
		for off := uint64(0); off < 18; off++ {
			m.setReg(1, dataVA+0x40+off)
			le.PutUint64(m.ram[testRegs+RegPC:], codeVA)
			le.PutUint64(m.ram[testCPU+CPUBudget:], 10)
			switch ev := ref.Run(testCPU, testRegs, 10); ev {
			case EvSyscall:
				got += "."
			case evMisaligned:
				got += "F"
			default:
				got += fmt.Sprint(ev)
			}
		}
		if got != c.native {
			t.Errorf("%s: %s, Linux %s", c.name, got, c.native)
		}
	}
}

// What MRS of the ID registers gives on an Apple M4 under Linux, but for
// the algorithm of pointer authentication (API 5 there) and for SVE, which
// it does not have, with every feature enabled; and with none of the
// optional ones.
func TestIDRegisters(t *testing.T) {
	m := newMachine(t)
	m.e.SetPGD(testPGD)
	ref := NewInterpreter(m.ram, nil)
	regs := []uint32{0xd5380600, 0xd5380620, 0xd5380640, 0xd5380400, 0xd5380420, 0xd5380700, 0xd5380720, 0xd5380740, 0xd5380480}
	var code []uint32
	for i, r := range regs {
		code = append(code, r|uint32(i))
	}
	m.code(codeVA, append(code, svc)...)
	all := SupportedISA | IsaFP16 | IsaFHM | isaJSCVT | IsaFCMA | IsaFRINTTS | IsaBF16 | IsaAFP
	for _, c := range []struct {
		isa  uint64
		want []uint64
	}{
		{all, []uint64{0x0021100110212120, 0x0000101110211102, 0, 0x0001000100110011, 0, 0x00000111ff000000, 0x0000100000000000, 0x0000000100000000, 0x100000}},
		{0, []uint64{0, 0, 0, 0x11, 0, 0x00000111ff000000, 0, 0, 0}},
		{0xff, []uint64{0x0000000100212120, 0, 0, 0x11, 0, 0x00000111ff000000, 0, 0, 0}},
	} {
		ref.isa = c.isa
		le.PutUint64(m.ram[testRegs+RegPC:], codeVA)
		le.PutUint64(m.ram[testCPU+CPUBudget:], 10)
		if ev := ref.Run(testCPU, testRegs, 10); ev != EvSyscall {
			t.Fatalf("event %d", ev)
		}
		for i, want := range c.want {
			if got := m.reg(i); got != want {
				t.Errorf("isa %#x: register %08x reads %#x, want %#x", c.isa, regs[i], got, want)
			}
		}
	}
	if got := ref.SetISA(isaFlagM2 | IsaLRCPC2 | isaDPB2 | 2); got != 0 {
		t.Errorf("features without what they need: %#x", got)
	}
}

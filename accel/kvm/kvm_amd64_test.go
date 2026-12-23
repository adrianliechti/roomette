//go:build linux

package kvm

import (
	"bytes"
	"encoding/binary"
	"math/rand/v2"
	"testing"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/x64"
)

var (
	syscallCode = []byte{0x0f, 0x05}
	// mov (%rdi),%rax; syscall; nop; mov %rsi,(%rdi); syscall
	accessCode = []byte{0x48, 0x8b, 0x07, 0x0f, 0x05, 0x90, 0x48, 0x89, 0x37, 0x0f, 0x05}
	// inc %rax; jmp .-3
	loopCode = []byte{0x48, 0xff, 0xc0, 0xeb, 0xfb}
	// rdtsc; mov %rax,%rsi; mov %rdx,%rdi; rdtscp; syscall
	clockCode = []byte{0x0f, 0x31, 0x48, 0x89, 0xc6, 0x48, 0x89, 0xd7, 0x0f, 0x01, 0xf9, 0x0f, 0x05}
	otherCode = map[string][]byte{
		"UD2":      {0x0f, 0x0b},
		"INT3":     {0xcc},
		"HLT":      {0xf4},
		"INT 80":   {0xcd, 0x80},
		"divide":   {0xf7, 0xf7}, // by the first argument
		"RDFSBASE": {0xf3, 0x48, 0x0f, 0xae, 0xc0},
		"IN":       {0xec},
	}
	// add $1 to each general register, to the 32-bit lanes of each vector
	// register with VPSUBD of all ones, and FLD1; FLDPI on the x87.
	changeCode = func() (code []byte) {
		for r := range byte(16) {
			code = append(code, 0x48|r>>3, 0x83, 0xc0|r&7, r+1)
		}
		for r := range byte(16) {
			// vpcmpeqd %ymmR,%ymmR,%ymmR
			code = append(code, 0xc4, 0x41|(^r>>3&1)<<7|(^r>>3&1)<<5, ^r&15<<3|5, 0x76, 0xc0|r&7<<3|r&7)
		}
		return append(code, 0xd9, 0xe8, 0xd9, 0xeb, 0x0f, 0x05)
	}()
)

const storeOffset = 6

func returnCode(value uint64) []byte {
	return append(binary.LittleEndian.AppendUint32([]byte{0xb8}, uint32(value)), 0x0f, 0x05) // mov $value,%eax
}

func (g *guest) f() *guestFrame { return (*guestFrame)(unsafe.Pointer(&g.frame()[0])) }

func (g *guest) setPC(pc uint64) {
	f := g.f()
	f.rip, f.flags = pc, fixedFlags
	if f.cw == 0 {
		f.cw, f.tw, f.mxcsr = 0x37f, 0xffff, 0x1f80
	}
}
func (g *guest) pc() uint64               { return g.f().rip }
func (g *guest) setArguments(a, b uint64) { g.f().gpr[7], g.f().gpr[6] = a, b }
func (g *guest) result() uint64           { return g.f().gpr[0] }
func (g *guest) counter() uint64          { return g.f().gpr[2]<<32 | g.f().gpr[0] }

func (g *guest) randomFrame(r *rand.Rand) {
	frame := g.frame()
	for i := 0; i < 128; i += 8 {
		binary.LittleEndian.PutUint64(frame[i:], r.Uint64())
	}
	for i := 448; i < 448+2048; i += 8 {
		binary.LittleEndian.PutUint64(frame[i:], r.Uint64())
	}
	f := g.f()
	f.gpr[4] = r.Uint64() % userLimit
	f.fsBase, f.gsBase = r.Uint64()%userLimit, r.Uint64()%userLimit
	f.flags = r.Uint64()&guestFlags | fixedFlags
	f.mxcsr = 0x1f80 | r.Uint32()&0x603f
	f.cw, f.sw = 0x37f, uint16(r.Uint32()&7)<<11
	f.tw = 0xffff
	for i := range f.st {
		clear(f.st[i][:])
		if r.Uint32()&1 != 0 {
			binary.LittleEndian.PutUint64(f.st[i][:], 1<<63|r.Uint64())
			binary.LittleEndian.PutUint16(f.st[i][8:], uint16(1+r.Uint32()&0x3fff))
			f.tw &^= 3 << (2 * i)
		}
	}
}

// expectSyscall changes a frame as SYSCALL does.
func (g *guest) expectSyscall(frame []byte) {
	f := (*guestFrame)(unsafe.Pointer(&frame[0]))
	f.rip += 2
	f.gpr[1], f.gpr[11] = f.rip, f.flags
}

func (g *guest) expectChanged() {
	f := g.f()
	for i, got := range f.gpr {
		if want := uint64(i + 1); got != want && i != 1 && i != 11 {
			g.t.Errorf("general register %d is %#x, want %#x", i, got, want)
		}
	}
	for i := range f.zmm {
		if want := bytes.Repeat([]byte{0xff}, 32); !bytes.Equal(f.zmm[i][:32], want) || f.zmm[i][32] != 0 {
			g.t.Errorf("vector register %d is %x", i, f.zmm[i])
		}
	}
	// Two pushes leave the top at 6, and the tag word says what is there.
	if f.sw>>11&7 != 6 || f.tw != 0x0fff || binary.LittleEndian.Uint16(f.st[7][8:]) != 0x3fff || binary.LittleEndian.Uint16(f.st[6][8:]) != 0x4000 {
		g.t.Errorf("x87 status %#x, tags %#x, registers %x", f.sw, f.tw, f.st)
	}
}

// The guest sees Roomette's CPU, not the host's.
func TestCPUID(t *testing.T) {
	g := newGuest(t)
	g.load([]byte{0x0f, 0xa2, 0x0f, 0x05}) // cpuid; syscall
	for _, leaf := range []struct{ leaf, sub uint32 }{{0, 0}, {1, 0}, {2, 0}, {7, 0}, {0xd, 0}, {0xd, 1}, {0xd, 2}, {0x80000000, 0}, {0x80000001, 0}} {
		g.setPC(codeAddress)
		f := g.f()
		f.gpr[0], f.gpr[1] = uint64(leaf.leaf), uint64(leaf.sub)
		g.want(syscallExit)
		a, b, _, d := x64.CPUID(g.vm.SupportedFeatures(), leaf.leaf, leaf.sub)
		if f.gpr[0] != uint64(a) || f.gpr[3] != uint64(b) || f.gpr[2] != uint64(d) {
			t.Errorf("leaf %#x:%d is %#x, %#x, %#x, want %#x, %#x, %#x", leaf.leaf, leaf.sub, f.gpr[0], f.gpr[3], f.gpr[2], a, b, d)
		}
	}
}

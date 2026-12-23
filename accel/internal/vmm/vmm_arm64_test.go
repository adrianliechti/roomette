//go:build linux || darwin

package vmm

import (
	"encoding/binary"
	"math/rand/v2"
	"testing"
	"unsafe"

	"github.com/adrianliechti/roomette/accel"
)

func words(list ...uint32) (code []byte) {
	for _, w := range list {
		code = binary.LittleEndian.AppendUint32(code, w)
	}
	return code
}

const svc = 0xd4000001

var (
	syscallCode = words(svc)
	accessCode  = words(0xf9400020, svc, 0xf9000022, svc) // LDR X0, [X1]; STR X2, [X1]
	loopCode    = words(0x91000400, 0x17ffffff)           // ADD X0, X0, #1; B
	clockCode   = words(0xd53be040, svc)                  // MRS X0, CNTVCT_EL0
	otherCode   = map[string][]byte{
		"UDF":     words(0),
		"BRK":     words(0xd4200000),
		"HVC":     words(0xd4000002),
		"WFI":     words(0xd503207f),
		"ISAR0":   words(0xd5380600),
		"CTR":     words(0xd53b0020),
		"CNTPCT":  words(0xd53be020),
		"CNTFRQ=": words(0xd51be000),
		"SVE":     words(0x04bf5000), // RDVL X0, #0
	}
	changeCode = func() []byte {
		var list []uint32
		for r := range uint32(31) {
			list = append(list, 0x91000000|(r+1)<<10|r<<5|r) // ADD Xr, Xr, #r+1
		}
		for r := range uint32(32) {
			list = append(list, 0x4f07e7e0|r) // MOVI Vr.16B, #255
		}
		// ADD SP, SP, #32; MSR TPIDR_EL0, X5; MSR FPSR, X1; CMP X0, X0
		return words(append(list, 0x910083ff, 0xd51bd045, 0xd51b4421, 0xeb00001f, svc)...)
	}()
)

const storeOffset = 8

func returnCode(value uint64) []byte { return words(0xd2800000|uint32(value)<<5, svc) } // MOVZ X0

func (g *guest) f() *guestFrame { return (*guestFrame)(unsafe.Pointer(&g.frame()[0])) }

func (g *guest) setPC(pc uint64)          { g.f().pc = pc }
func (g *guest) pc() uint64               { return g.f().pc }
func (g *guest) setArguments(a, b uint64) { g.f().x[1], g.f().x[2] = a, b }
func (g *guest) result() uint64           { return g.f().x[0] }
func (g *guest) counter() uint64          { return g.f().x[0] }

func (g *guest) randomFrame(r *rand.Rand) {
	f := g.f()
	for i := range f.x {
		f.x[i] = r.Uint64()
	}
	for i := range f.v {
		f.v[i] = [2]uint64{r.Uint64(), r.Uint64()}
	}
	f.sp, f.tls = r.Uint64(), r.Uint64()
	f.nzcv = r.Uint32() & 0xf0000000
	f.fpcr = r.Uint32() & (31 << 22) // rounding, FZ, DN and AHP
	f.fpsr = r.Uint32() & (1<<27 | 0x9f)
}

// expectSyscall changes a frame as SVC does.
func (g *guest) expectSyscall(frame []byte) {
	(*guestFrame)(unsafe.Pointer(&frame[0])).pc += 4
}

func (g *guest) expectChanged() {
	f := g.f()
	for i, got := range f.x {
		if got != uint64(i+1) {
			g.t.Errorf("X%d is %#x", i, got)
		}
	}
	for i, got := range f.v {
		if got != [2]uint64{^uint64(0), ^uint64(0)} {
			g.t.Errorf("V%d is %x", i, got)
		}
	}
	if f.sp != 32 || f.tls != 6 || f.fpsr != 2 || f.nzcv != 6<<28 {
		g.t.Errorf("SP %#x, TPIDR_EL0 %#x, FPSR %#x, flags %#x", f.sp, f.tls, f.fpsr, f.nzcv)
	}
}

// Reads of the counter change their destination and nothing else.
func TestCounterRegisters(t *testing.T) {
	g := newGuest(t)
	random := rand.New(rand.NewPCG(3, 4))
	for r := range uint32(32) {
		for _, register := range []uint32{0xd53be000, 0xd53be040} { // CNTFRQ_EL0, CNTVCT_EL0
			g.load(words(register|r, svc))
			g.randomFrame(random)
			want := *g.f()
			before := g.now()
			g.want(syscallExit)
			got := *g.f()
			want.pc += 8
			if r != 31 {
				if value := got.x[r]; register&0x40 == 0 && value != 1e9 || register&0x40 != 0 && (value < before || value > g.now()) {
					t.Errorf("read %d to X%d", value, r)
				}
				want.x[r] = got.x[r]
			}
			if got != want {
				t.Errorf("a read to X%d changed other registers:\n%+v\n%+v", r, got, want)
			}
		}
	}
}

// Linux ignores the top byte of a user address.
func TestTaggedAddress(t *testing.T) {
	g := newGuest(t)
	g.load(accessCode)
	const tag = 0xa5 << 56
	g.setArguments(tag|dataAddress, 0)
	g.want(accel.Exit{Reason: accel.PageFault, Address: dataAddress, Access: accel.Read})
	page := g.page()
	binary.LittleEndian.PutUint64(g.physical(page), 77)
	g.protect(dataAddress, page, readOnly)
	g.want(syscallExit)
	if got := g.result(); got != 77 {
		t.Fatalf("read %d", got)
	}
}

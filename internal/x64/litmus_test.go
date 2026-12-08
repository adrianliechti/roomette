//go:build !race

package x64

import (
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// The litmus tests of x86-64's memory order (x86-TSO), on CPUs that run at
// once on the same memory, as the guest's do (Share): each thread of a
// test is a CPU, and its code a loop of rounds that all threads begin
// together (at a barrier of LOCK XADD), with a short random wait, and
// whose outcome the first thread counts. An outcome that x86-64 forbids
// must never come out, on any host: on an ARM64 host the translator's
// order (order_arm64.go) and the interpreter's fences are what keep it
// from coming out. SB's outcome, which x86-64 allows, is counted.
//
// ROOMETTE_LITMUS is how many rounds each test runs: more for a stress
// test on an ARM64 host, where it can show what a weaker order lets out
// (TestLitmusRelaxed). QEMU and an x86-64 host keep x86-64's order anyway.
func TestLitmus(t *testing.T) {
	rounds := litmusRounds(4000, 500)
	defer func(o Ordering) { Order = o }(Order)
	Order = OrderTSO
	for _, native := range []bool{true, false} {
		for _, l := range litmusTests {
			n := rounds
			if !native {
				n = max(n/8, 100) // the interpreter is slower
			}
			name := l.name + "/translated"
			if !native {
				name = l.name + "/interpreted"
			}
			t.Run(name, func(t *testing.T) {
				hist := runLitmus(t, l, n, native)
				litmusReport(t, l, hist, n, true)
			})
		}
	}
}

// TestLitmusRelaxed runs the tests of the translator with OrderRelaxed and
// OrderScalar, which keep less than x86-64's order on an ARM64 host, and
// tells what came out: on ARM64 hardware the forbidden outcomes should,
// some of them, which shows that the tests can see them. It fails on
// nothing.
func TestLitmusRelaxed(t *testing.T) {
	if runtime.GOARCH != "arm64" {
		t.Skip("an x86-64 host keeps x86-64's order")
	}
	rounds := litmusRounds(4000, 500)
	defer func(o Ordering) { Order = o }(Order)
	for _, o := range []struct {
		name  string
		order Ordering
	}{{"relaxed", OrderRelaxed}, {"scalar", OrderScalar}} {
		Order = o.order
		for _, l := range litmusTests {
			t.Run(l.name+"/"+o.name, func(t *testing.T) {
				hist := runLitmus(t, l, rounds, true)
				litmusReport(t, l, hist, rounds, false)
			})
		}
	}
}

// litmusRounds is ROOMETTE_LITMUS, or n (short with -short).
func litmusRounds(n, short int) int {
	if v, err := strconv.Atoi(os.Getenv("ROOMETTE_LITMUS")); err == nil && v > 0 {
		return v
	}
	if testing.Short() {
		return short
	}
	return n
}

// litmusReport tells how often each outcome came out, and fails on one that
// x86-64 forbids, if strict.
func litmusReport(t *testing.T, l litmus, hist [256]uint32, rounds int, strict bool) {
	var forbidden, weak uint32
	var seen []string
	for i, n := range hist {
		if n == 0 {
			continue
		}
		o := litmusOutcome(i)
		switch {
		case l.forbidden != nil && l.forbidden(o):
			forbidden += n
			seen = append(seen, fmt.Sprintf("%s: %d times", l.show(o), n))
		case l.weak != nil && l.weak(o):
			weak += n
		}
	}
	var sum uint32
	for _, n := range hist {
		sum += n
	}
	if int(sum) != rounds {
		t.Errorf("%d outcomes of %d rounds", sum, rounds)
	}
	switch {
	case forbidden != 0 && strict:
		t.Errorf("%d of %d rounds had an outcome that x86-64 forbids:\n\t%s", forbidden, rounds, strings.Join(seen, "\n\t"))
	case forbidden != 0:
		t.Logf("%d of %d rounds had an outcome that x86-64 forbids:\n\t%s", forbidden, rounds, strings.Join(seen, "\n\t"))
	case l.weak != nil:
		t.Logf("%d of %d rounds had the outcome that x86-64 allows: %s", weak, rounds, l.weakShow)
	}
}

// What each thread saw, two bits of each.
func litmusOutcome(i int) (o [4]uint32) {
	for k := range o {
		o[k] = uint32(i) >> (2 * k) & 3
	}
	return
}

// A litmus test: body is what thread k does in a round, and leaves what it
// saw in EAX; post is what the first thread does after a round, before it
// counts, with what it saw in EAX, and may change that. reset are the
// places (eight bytes each) that the first thread then sets to zero.
type litmus struct {
	name      string
	threads   int
	body      func(a *guestAsm, k int)
	post      func(a *guestAsm)
	reset     []int32
	forbidden func(o [4]uint32) bool
	show      func(o [4]uint32) string
	weak      func(o [4]uint32) bool
	weakShow  string
}

// Where the data of a test is, from RBX: each in a cache line of its own.
const (
	lArrive = 0x000
	lX      = 0x040
	lY      = 0x080
	lFlag   = 0x0c0 // sixteen bytes
	lData   = 0x100 // sixty-four bytes
	lSeen   = 0x200 // what thread k saw at lSeen + 64k
	lCopy   = 0x300
	dataAt  = 0x2000
	histAt  = 0x4000
)

// Registers of the frame: RBX the data, R8 the rounds left, R9 the count
// of the barrier, R10 the random wait. The bodies use RAX, RCX, RDX, RSI,
// RDI and RBP.
const (
	gRAX, gRCX, gRDX, gRBX, gRSP, gRBP, gRSI, gRDI = 0, 1, 2, 3, 4, 5, 6, 7
	gR8, gR9, gR10                                 = 8, 9, 10
)

var litmusTests = []litmus{
	{
		name: "MP", threads: 2,
		body: func(a *guestAsm, k int) {
			if k == 0 {
				a.storeImm32(gRBX, lX, 1)
				a.storeImm32(gRBX, lY, 1)
				a.movImm32(gRAX, 0)
				return
			}
			a.load32(gRAX, gRBX, lY)
			a.load32(gRCX, gRBX, lX)
			a.pack()
		},
		reset:     []int32{lX, lY},
		forbidden: func(o [4]uint32) bool { return o[1] == 1 },
		show:      func(o [4]uint32) string { return "thread 1 saw y=1 and then x=0" },
	},
	{
		name: "MP+rip", threads: 2,
		body: func(a *guestAsm, k int) {
			if k == 0 {
				a.storeRIP32(dataAt+lX, gRAX, 1)
				a.storeRIP32(dataAt+lY, gRAX, 1)
				a.movImm32(gRAX, 0)
				return
			}
			a.loadRIP32(gRAX, dataAt+lY)
			a.loadRIP32(gRCX, dataAt+lX)
			a.pack()
		},
		reset:     []int32{lX, lY},
		forbidden: func(o [4]uint32) bool { return o[1] == 1 },
		show:      func(o [4]uint32) string { return "thread 1 saw y=1 and then x=0" },
	},
	{
		name: "LB", threads: 2,
		body: func(a *guestAsm, k int) {
			mine, other := int32(lX), int32(lY)
			if k == 1 {
				mine, other = other, mine
			}
			a.load32(gRAX, gRBX, mine)
			a.storeImm32(gRBX, other, 1)
		},
		reset:     []int32{lX, lY},
		forbidden: func(o [4]uint32) bool { return o[0] == 1 && o[1] == 1 },
		show:      func(o [4]uint32) string { return "each thread saw the store that the other made after its load" },
	},
	{
		name: "SB", threads: 2,
		body:     sb(nil),
		reset:    []int32{lX, lY},
		weak:     func(o [4]uint32) bool { return o[0] == 0 && o[1] == 0 },
		weakShow: "neither thread saw the other's store",
	},
	{
		name: "SB+MFENCE", threads: 2,
		body:      sb(func(a *guestAsm) { a.emit(0x0f, 0xae, 0xf0) }),
		reset:     []int32{lX, lY},
		forbidden: func(o [4]uint32) bool { return o[0] == 0 && o[1] == 0 },
		show:      func(o [4]uint32) string { return "neither thread saw the other's store before its MFENCE" },
	},
	{
		name: "SB+XCHG", threads: 2,
		body: func(a *guestAsm, k int) {
			mine, other := int32(lX), int32(lY)
			if k == 1 {
				mine, other = other, mine
			}
			a.movImm32(gRAX, 1)
			a.mem(nil, false, []byte{0x87}, gRAX, gRBX, mine) // xchg
			a.load32(gRAX, gRBX, other)
		},
		reset:     []int32{lX, lY},
		forbidden: func(o [4]uint32) bool { return o[0] == 0 && o[1] == 0 },
		show:      func(o [4]uint32) string { return "neither thread saw the other's XCHG" },
	},
	{
		name: "SB+LOCK", threads: 2,
		body: func(a *guestAsm, k int) {
			mine, other := int32(lX), int32(lY)
			if k == 1 {
				mine, other = other, mine
			}
			a.mem([]byte{0xf0}, false, []byte{0x83}, 0, gRBX, mine) // lock add dword [mine], 1
			a.emit(1)
			a.load32(gRAX, gRBX, other)
		},
		reset:     []int32{lX, lY},
		forbidden: func(o [4]uint32) bool { return o[0] == 0 && o[1] == 0 },
		show:      func(o [4]uint32) string { return "neither thread saw the other's LOCK ADD" },
	},
	{
		name: "IRIW", threads: 4,
		body: func(a *guestAsm, k int) {
			switch k {
			case 0:
				a.storeImm32(gRBX, lX, 1)
				a.movImm32(gRAX, 0)
			case 1:
				a.storeImm32(gRBX, lY, 1)
				a.movImm32(gRAX, 0)
			case 2:
				a.load32(gRAX, gRBX, lX)
				a.load32(gRCX, gRBX, lY)
				a.pack()
			case 3:
				a.load32(gRAX, gRBX, lY)
				a.load32(gRCX, gRBX, lX)
				a.pack()
			}
		},
		reset:     []int32{lX, lY},
		forbidden: func(o [4]uint32) bool { return o[2] == 1 && o[3] == 1 },
		show:      func(o [4]uint32) string { return "thread 2 saw x=1 then y=0, and thread 3 y=1 then x=0" },
	},
	{
		name: "2+2W", threads: 2,
		body: func(a *guestAsm, k int) {
			first, second := int32(lX), int32(lY)
			if k == 1 {
				first, second = second, first
			}
			a.storeImm32(gRBX, first, 1)
			a.storeImm32(gRBX, second, 2)
			a.movImm32(gRAX, 0)
		},
		post: func(a *guestAsm) {
			// Whether x and y are both 1: each thread's first store
			// came last.
			a.load32(gRAX, gRBX, lX)
			a.load32(gRCX, gRBX, lY)
			a.regs(false, 0x21, gRCX, gRAX) // and eax, ecx
			a.regs(false, 0x83, 6, gRAX)    // xor eax, 2
			a.emit(2)
			a.regs(false, 0x83, 7, gRAX) // cmp eax, 3
			a.emit(3)
			a.emit(0x0f, 0x94, 0xc0, 0x0f, 0xb6, 0xc0) // sete al; movzx eax, al
		},
		reset:     []int32{lX, lY},
		forbidden: func(o [4]uint32) bool { return o[0] == 1 },
		show:      func(o [4]uint32) string { return "x and y were 1: each thread's second store came before its first" },
	},
	{
		name: "S", threads: 2,
		body: func(a *guestAsm, k int) {
			if k == 0 {
				a.storeImm32(gRBX, lX, 2)
				a.storeImm32(gRBX, lY, 1)
				a.movImm32(gRAX, 0)
				return
			}
			a.load32(gRAX, gRBX, lY)
			a.storeImm32(gRBX, lX, 1)
		},
		post: func(a *guestAsm) {
			a.load32(gRAX, gRBX, lX)
			a.regs(false, 0x83, 7, gRAX) // cmp eax, 2
			a.emit(2)
			a.emit(0x0f, 0x94, 0xc0, 0x0f, 0xb6, 0xc0) // sete al; movzx eax, al
		},
		reset:     []int32{lX, lY},
		forbidden: func(o [4]uint32) bool { return o[0] == 1 && o[1] == 1 },
		show:      func(o [4]uint32) string { return "thread 1 saw y=1, and its store of x came before thread 0's" },
	},
	{
		name: "MP+vectors", threads: 2,
		body: func(a *guestAsm, k int) {
			if k == 0 {
				// XMM0 is all ones.
				a.mem([]byte{0xf3}, false, []byte{0x0f, 0x7f}, 0, gRBX, lData) // movdqu [data], xmm0
				a.mem([]byte{0xf3}, false, []byte{0x0f, 0x7f}, 0, gRBX, lFlag) // movdqu [flag], xmm0
				a.movImm32(gRAX, 0)
				return
			}
			a.mem([]byte{0xf3}, false, []byte{0x0f, 0x6f}, 1, gRBX, lFlag) // movdqu xmm1, [flag]
			a.mem([]byte{0xf3}, false, []byte{0x0f, 0x6f}, 2, gRBX, lData) // movdqu xmm2, [data]
			a.emit(0x66, 0x0f, 0x7e, 0xc8)                                 // movd eax, xmm1
			a.emit(0x83, 0xe0, 0x01)                                       // and eax, 1
			a.emit(0x66, 0x0f, 0xd7, 0xca)                                 // pmovmskb ecx, xmm2
			a.emit(0x81, 0xf9, 0xff, 0xff, 0, 0)                           // cmp ecx, 0xffff
			a.emit(0x0f, 0x95, 0xc1, 0x0f, 0xb6, 0xc9)                     // setne cl; movzx ecx, cl
			a.pack()
		},
		reset:     []int32{lFlag, lFlag + 8, lData, lData + 8},
		forbidden: func(o [4]uint32) bool { return o[1]&3 == 3 },
		show: func(o [4]uint32) string {
			return "thread 1 saw the flag, and then not all of the data stored before it"
		},
	},
	{
		name: "MP+strings", threads: 2,
		body: func(a *guestAsm, k int) {
			if k == 0 {
				// REP STOSB of 64 bytes of ones, then the flag.
				a.lea(gRDI, gRBX, lData)
				a.movImm32(gRCX, 64)
				a.movImm32(gRAX, 1)
				a.emit(0xf3, 0xaa)
				a.storeImm32(gRBX, lFlag, 1)
				a.movImm32(gRAX, 0)
				return
			}
			// The flag, then REP MOVSB of the data, all of whose
			// bytes must be ones if the flag was.
			a.load32(gRBP, gRBX, lFlag)
			a.lea(gRSI, gRBX, lData)
			a.lea(gRDI, gRBX, lCopy)
			a.movImm32(gRCX, 64)
			a.emit(0xf3, 0xa4)
			a.load64(gRAX, gRBX, lCopy)
			for i := int32(8); i < 64; i += 8 {
				a.mem(nil, true, []byte{0x23}, gRAX, gRBX, lCopy+i) // and rax, [copy+i]
			}
			a.emit(0x48, 0xba) // mov rdx, imm64
			a.emit(binary.LittleEndian.AppendUint64(nil, 0x0101010101010101)...)
			a.regs(true, 0x39, gRDX, gRAX)             // cmp rax, rdx
			a.emit(0x0f, 0x95, 0xc1, 0x0f, 0xb6, 0xc9) // setne cl; movzx ecx, cl
			a.regs(false, 0x89, gRBP, gRAX)            // mov eax, ebp
			a.pack()
		},
		reset:     []int32{lFlag, lData, lData + 8, lData + 16, lData + 24, lData + 32, lData + 40, lData + 48, lData + 56},
		forbidden: func(o [4]uint32) bool { return o[1]&3 == 3 },
		show: func(o [4]uint32) string {
			return "thread 1 saw the flag, and then not all of what REP STOSB stored before it"
		},
	},
}

// sb is the body of SB: a store of its own place, fence, and a load of the
// other thread's.
func sb(fence func(a *guestAsm)) func(a *guestAsm, k int) {
	return func(a *guestAsm, k int) {
		mine, other := int32(lX), int32(lY)
		if k == 1 {
			mine, other = other, mine
		}
		a.storeImm32(gRBX, mine, 1)
		if fence != nil {
			fence(a)
		}
		a.load32(gRAX, gRBX, other)
	}
}

// runLitmus runs l for rounds, its threads on CPUs that share memory, and
// gives how often each outcome came out.
func runLitmus(t *testing.T, l litmus, rounds int, native bool) (hist [256]uint32) {
	m := &testMemory{}
	m.access = [5]uint8{5, 5, 3, 1, 3}
	ends := make([]uint64, l.threads)
	for k := range l.threads {
		a := &guestAsm{org: uint64(k) * 0x400}
		litmusThread(a, l, k)
		if len(a.b) > 0x400 {
			t.Fatalf("thread %d: %d bytes of code", k, len(a.b))
		}
		copy(m.page[a.org>>12][a.org&0xfff:], a.b)
		ends[k] = a.org + uint64(len(a.b)) - 1
	}
	cpus := make([]*CPU, l.threads)
	// As the CPUs of a guest do, they run the code that any of them
	// translated.
	code := NewCode(true)
	for k := range cpus {
		c := New(make([]byte, 4096), m)
		c.Share()
		if native {
			c.ShareCode(code)
			c.EnableNative()
			if c.eng == nil || !c.eng.ready() {
				t.Skip("executable memory unavailable")
			}
		}
		defer c.Close()
		r := c.frame(128)
		r.flags, r.fpuCW, r.fpuTW, r.mxcsr, r.xcr0 = 0x202, 0x37f, 0xffff, 0x1f80, taskXCR0()
		r.rip = uint64(k) * 0x400
		r.gpr[gRBX], r.gpr[gR8], r.gpr[gR10] = dataAt, uint64(rounds), uint64(k+1)*0x9e3779b9
		for i := range 16 {
			r.zmm[0][i] = 0xff
		}
		cpus[k] = c
	}
	var wg sync.WaitGroup
	for k, c := range cpus {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := c.frame(128)
			for {
				ev := run(c, 1<<14)
				if ev == gpf && r.rip == ends[k] {
					return
				}
				if ev != EvBudget {
					// The others would wait at a barrier for this
					// one for ever.
					panic(fmt.Sprintf("%s: thread %d: event %d at %#x (address %#x)", l.name, k, ev, r.rip, le.Uint64(c.ram[48:])))
				}
				runtime.Gosched()
			}
		}()
	}
	wg.Wait()
	for i := range hist {
		hist[i] = binary.LittleEndian.Uint32(m.page[histAt>>12][4*i:])
	}
	return hist
}

// litmusThread makes the code of thread k of l: its rounds, each begun and
// ended at a barrier, after which the first thread counts the outcome.
func litmusThread(a *guestAsm, l litmus, k int) {
	n := int32(l.threads)
	barrier := func() {
		a.movImm32(gRAX, 1)
		a.mem([]byte{0xf0}, false, []byte{0x0f, 0xc1}, gRAX, gRBX, lArrive) // lock xadd [arrive], eax
		a.regs(false, 0x81, 0, gR9)                                         // add r9d, n
		a.emit(binary.LittleEndian.AppendUint32(nil, uint32(n))...)
		spin := len(a.b)
		a.emit(0xf3, 0x90) // pause
		a.load32(gRAX, gRBX, lArrive)
		a.regs(false, 0x39, gR9, gRAX) // cmp eax, r9d
		a.jcc(0x82, spin)              // jb
	}
	top := len(a.b)
	barrier()
	// A wait of 0 to 63 turns of a loop.
	a.emit(0x45, 0x69, 0xd2) // imul r10d, r10d, imm32
	a.emit(binary.LittleEndian.AppendUint32(nil, 1103515245)...)
	a.regs(false, 0x81, 0, gR10) // add r10d, 12345
	a.emit(binary.LittleEndian.AppendUint32(nil, 12345)...)
	a.regs(false, 0x89, gR10, gRCX) // mov ecx, r10d
	a.emit(0xc1, 0xe9, 26)          // shr ecx, 26
	a.regs(false, 0x85, gRCX, gRCX) // test ecx, ecx
	skip := a.jccForward(0x84)      // jz
	wait := len(a.b)
	a.emit(0xff, 0xc9) // dec ecx
	a.jcc(0x85, wait)  // jnz
	a.bind(skip)
	l.body(a, k)
	a.store32(gRBX, lSeen+64*int32(k), gRAX)
	barrier()
	if k == 0 {
		if l.post != nil {
			l.post(a)
		} else {
			a.load32(gRAX, gRBX, lSeen)
		}
		for j := int32(1); j < n; j++ {
			a.load32(gRCX, gRBX, lSeen+64*j)
			a.emit(0xc1, 0xe1, byte(2*j)) // shl ecx, 2j
			a.regs(false, 0x09, gRCX, gRAX)
		}
		a.movImm32(gRDI, histAt)
		a.emit(0xff, 0x04, 0x87) // inc dword [rdi+rax*4]
		for _, at := range l.reset {
			a.mem(nil, true, []byte{0xc7}, 0, gRBX, at) // mov qword [at], 0
			a.emit(0, 0, 0, 0)
		}
	}
	a.regs(true, 0xff, 1, gR8) // dec r8
	a.jcc(0x85, top)           // jnz
	a.emit(0xf4)               // hlt
}

// A guestAsm makes the few instructions of x86-64 that the litmus tests
// need, for code at org.
type guestAsm struct {
	b   []byte
	org uint64
}

func (a *guestAsm) emit(b ...byte) { a.b = append(a.b, b...) }

func (a *guestAsm) rex(w bool, reg, rm int) {
	r := byte(0x40)
	if w {
		r |= 8
	}
	r |= byte(reg>>3) << 2
	r |= byte(rm >> 3)
	if r != 0x40 {
		a.emit(r)
	}
}

// mem emits prefixes, op and the operands register reg and [base+disp].
func (a *guestAsm) mem(prefix []byte, w bool, op []byte, reg, base int, disp int32) {
	a.emit(prefix...)
	a.rex(w, reg, base)
	a.emit(op...)
	a.emit(byte(0x80 | (reg&7)<<3 | base&7))
	if base&7 == gRSP {
		a.emit(0x24)
	}
	a.emit(binary.LittleEndian.AppendUint32(nil, uint32(disp))...)
}

// regs emits op with register operands reg (or an opcode extension) and
// rm.
func (a *guestAsm) regs(w bool, op byte, reg, rm int) {
	a.rex(w, reg, rm)
	a.emit(op, byte(0xc0|(reg&7)<<3|rm&7))
}

func (a *guestAsm) load32(r, base int, disp int32) { a.mem(nil, false, []byte{0x8b}, r, base, disp) }
func (a *guestAsm) load64(r, base int, disp int32) { a.mem(nil, true, []byte{0x8b}, r, base, disp) }
func (a *guestAsm) store32(base int, disp int32, r int) {
	a.mem(nil, false, []byte{0x89}, r, base, disp)
}
func (a *guestAsm) lea(r, base int, disp int32) { a.mem(nil, true, []byte{0x8d}, r, base, disp) }

func (a *guestAsm) storeImm32(base int, disp int32, v uint32) {
	a.mem(nil, false, []byte{0xc7}, 0, base, disp)
	a.emit(binary.LittleEndian.AppendUint32(nil, v)...)
}

func (a *guestAsm) movImm32(r int, v uint32) {
	a.rex(false, 0, r)
	a.emit(0xb8 + byte(r&7))
	a.emit(binary.LittleEndian.AppendUint32(nil, v)...)
}

// loadRIP32 and storeRIP32 address at relative to the instruction pointer:
// where in its page that is, the translator knows.
func (a *guestAsm) loadRIP32(r int, at uint64) {
	a.emit(0x8b, byte(r&7)<<3|5)
	a.emit(binary.LittleEndian.AppendUint32(nil, uint32(at-(a.org+uint64(len(a.b))+4)))...)
}

func (a *guestAsm) storeRIP32(at uint64, _ int, v uint32) {
	a.emit(0xc7, 5)
	a.emit(binary.LittleEndian.AppendUint32(nil, uint32(at-(a.org+uint64(len(a.b))+8)))...)
	a.emit(binary.LittleEndian.AppendUint32(nil, v)...)
}

// pack makes EAX what EAX and ECX were, as bits 0 and 1.
func (a *guestAsm) pack() {
	a.emit(0xd1, 0xe1)              // shl ecx, 1
	a.regs(false, 0x09, gRCX, gRAX) // or eax, ecx
}

func (a *guestAsm) jcc(cc byte, to int) {
	a.emit(0x0f, cc)
	a.emit(binary.LittleEndian.AppendUint32(nil, uint32(to-(len(a.b)+4)))...)
}

func (a *guestAsm) jccForward(cc byte) int {
	a.emit(0x0f, cc, 0, 0, 0, 0)
	return len(a.b)
}

func (a *guestAsm) bind(at int) {
	binary.LittleEndian.PutUint32(a.b[at-4:], uint32(len(a.b)-at))
}

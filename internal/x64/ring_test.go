//go:build amd64 || arm64

package x64

import (
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"strconv"
	"testing"
)

// A callProgram is a random program of calls and returns, in pages 0 and 1:
// functions that call others after them, directly, through a register or
// through the table in page 3, and that return with RET, with RET 16 past
// two arguments, past the five bytes after the call, or by way of another
// function that they jump to; a function that calls itself as deep as R12
// says, past the ring of calls; and calls that never return.
type callProgram struct {
	rng   *rand.Rand
	b     []byte // from at
	at    uint64
	fns   []callFn
	rel   []callFix // rel32 to a function
	abs   []callFix // imm64 or the table's: a function's address
	entry uint64
}

type callFn struct {
	kind uint8
	at   uint64
}

type callFix struct{ pos, fn int }

const (
	retPlain = iota
	retArgs  // RET 16: the caller pushes two arguments
	retSkip  // past the MOV that the caller puts after the call
	retJump  // jumps to a later function that returns plainly
	retSelf  // the function that calls itself
)

func (p *callProgram) put(b ...byte) { p.b = append(p.b, b...) }

func (p *callProgram) put32(v uint32) { p.put(byte(v), byte(v>>8), byte(v>>16), byte(v>>24)) }

// alu puts an instruction that leaves every flag but AF defined.
func (p *callProgram) alu() {
	switch p.rng.IntN(6) {
	case 0:
		p.put(0x48, 0x05) // add rax, imm32
		p.put32(p.rng.Uint32())
	case 1:
		p.put(0x48, 0x31, 0xc3) // xor rbx, rax
	case 2:
		p.put(0x48, 0x81, 0xea) // sub rdx, imm32
		p.put32(p.rng.Uint32())
	case 3:
		p.put(0x48, 0x01, 0xde) // add rsi, rbx
	case 4:
		p.put(0x48, 0x8d, 0x7c, 0x58, 0x07) // lea rdi, [rax+rbx*2+7]
	default:
		p.put(0x48, 0xff, 0xc1) // inc rcx
	}
}

// call puts a call of function j, with what its kind needs around it.
func (p *callProgram) call(j int) {
	f := p.fns[j]
	if f.kind == retSelf {
		p.put(0x49, 0xc7, 0xc4) // mov r12, depth
		p.put32(uint32(1 + p.rng.IntN(50)))
	}
	if f.kind == retArgs {
		p.put(0x68) // push imm32, twice
		p.put32(p.rng.Uint32())
		p.put(0x68)
		p.put32(p.rng.Uint32())
	}
	switch p.rng.IntN(3) {
	case 0:
		p.put(0xe8) // call rel32
		p.rel = append(p.rel, callFix{len(p.b), j})
		p.put32(0)
	case 1:
		p.put(0x49, 0xbb) // mov r11, imm64; call r11
		p.abs = append(p.abs, callFix{len(p.b), j})
		p.put(0, 0, 0, 0, 0, 0, 0, 0)
		p.put(0x41, 0xff, 0xd3)
	default:
		p.put(0xff, 0x14, 0x25) // call [0x3000+8*j]
		p.put32(uint32(0x3000 + 8*j))
	}
	if f.kind == retSkip {
		p.put(0xb8, 0x11, 0x11, 0x11, 0x11) // mov eax, 0x11111111: skipped
	}
}

func newCallProgram(seed uint64) *callProgram {
	rng := rand.New(rand.NewPCG(seed, 11))
	p := &callProgram{rng: rng, at: []uint64{0, 0xe00, 0xf40, 0xfa0}[seed%4] + uint64(rng.IntN(64))}
	n := 3 + rng.IntN(5)
	p.fns = make([]callFn, n)
	for i := range p.fns {
		p.fns[i].kind = uint8(rng.IntN(4))
	}
	p.fns[rng.IntN(n)].kind = retSelf
	plain := func(after int) int { // a later function that returns plainly, or -1
		for j := after + 1; j < n; j++ {
			if p.fns[j].kind == retPlain {
				return j
			}
		}
		return -1
	}
	for i := range p.fns {
		if p.fns[i].kind == retJump && plain(i) < 0 {
			p.fns[i].kind = retPlain
		}
	}
	// Functions in an order of their own, and main among them.
	order := rng.Perm(n + 1)
	for _, i := range order {
		if i == n {
			p.entry = p.at + uint64(len(p.b))
			p.put(0x41, 0xbd) // mov r13d, rounds
			p.put32(uint32(2 + rng.IntN(4)))
			loop := len(p.b)
			for range 2 + rng.IntN(5) {
				p.alu()
				p.call(rng.IntN(n))
			}
			p.put(0x41, 0xff, 0xcd) // dec r13d
			p.put(0x0f, 0x85)       // jnz loop
			p.put32(uint32(loop - (len(p.b) + 4)))
			p.put(0xf4) // hlt
			continue
		}
		f := &p.fns[i]
		f.at = p.at + uint64(len(p.b))
		if f.kind == retSelf {
			p.put(0x49, 0xff, 0xcc) // dec r12
			p.put(0x74, 0x05)       // jz past the call
			p.put(0xe8)
			p.rel = append(p.rel, callFix{len(p.b), i})
			p.put32(0)
			p.alu()
			p.put(0xc3)
			continue
		}
		calls := 0
		for range 1 + rng.IntN(4) {
			switch k := rng.IntN(10); {
			case k < 2 && i < n-1 && calls < 2:
				p.call(i + 1 + rng.IntN(n-1-i))
				calls++
			case k == 2:
				p.put(0xe8, 0, 0, 0, 0, 0x5b) // call the next instruction; pop rbx
			default:
				p.alu()
			}
		}
		switch f.kind {
		case retPlain:
			if j := plain(i); j >= 0 && rng.IntN(4) == 0 {
				// To it by way of RET: it returns to this one's caller.
				p.put(0x48, 0xb8) // mov rax, imm64; push rax; ret
				p.abs = append(p.abs, callFix{len(p.b), j})
				p.put(0, 0, 0, 0, 0, 0, 0, 0)
				p.put(0x50, 0xc3)
				continue
			}
			p.put(0xc3)
		case retArgs:
			p.put(0xc2, 16, 0) // ret 16
		case retSkip:
			p.put(0x48, 0x83, 0x04, 0x24, 5) // add qword [rsp], 5
			p.put(0xc3)
		case retJump:
			p.put(0xe9) // jmp rel32
			p.rel = append(p.rel, callFix{len(p.b), plain(i)})
			p.put32(0)
		}
	}
	for _, f := range p.rel {
		le.PutUint32(p.b[f.pos:], uint32(p.fns[f.fn].at-(p.at+uint64(f.pos)+4)))
	}
	for _, f := range p.abs {
		le.PutUint64(p.b[f.pos:], p.fns[f.fn].at)
	}
	return p
}

// fits says whether the program is in pages 0 and 1.
func (p *callProgram) fits() bool { return p.at+uint64(len(p.b)) <= 0x2000 }

func (p *callProgram) load(m *testMemory) {
	m.page[0], m.page[1], m.page[3], m.page[4] = [4096]byte{}, [4096]byte{}, [4096]byte{}, [4096]byte{}
	for j, b := range p.b {
		at := p.at + uint64(j)
		m.page[at>>12][at&4095] = b
	}
	for j, f := range p.fns {
		le.PutUint64(m.page[3][8*j:], f.at)
	}
}

// Random programs of calls and returns run on the translator as on the
// interpreter, twice: the second time through blocks that are linked, and
// a ring of calls that has the first time's.
func TestRandomCalls(t *testing.T) {
	programs := uint64(400)
	if n, err := strconv.ParseUint(os.Getenv("ROOMETTE_RANDOM"), 10, 64); err == nil {
		programs = n
	}
	failed := 0
	for seed := uint64(1); seed <= programs && failed < 4; seed++ {
		p := newCallProgram(seed)
		if !p.fits() {
			continue
		}
		if problem := runCallProgram(t, p); problem != "" {
			failed++
			t.Errorf("seed %d: %s", seed, problem)
		}
	}
}

func runCallProgram(t *testing.T, p *callProgram) string {
	pair := newRandomPair(t)
	defer pair.close()
	for i := range pair.m {
		p.load(pair.m[i])
		pair.c[i].Flush(0, 0)
	}
	for round := range 2 {
		for _, r := range pair.r {
			r.gpr = [16]uint64{}
			r.gpr[4] = 0x5000 - 8
			r.rip, r.flags = p.entry, 0x202
		}
		ei, en := run(pair.c[0], 1<<20), run(pair.c[1], 1<<20)
		ri, rn := pair.r[0], pair.r[1]
		if en != ei || rn.rip != ri.rip {
			return fmt.Sprintf("round %d: event %d at %#x, the interpreter's is %d at %#x", round, en, rn.rip, ei, ri.rip)
		}
		if ei != gpf {
			return fmt.Sprintf("round %d: event %d at %#x, not the HLT's", round, ei, ri.rip)
		}
		for g := range ri.gpr {
			if rn.gpr[g] != ri.gpr[g] {
				return fmt.Sprintf("round %d: register %d is %#x, the interpreter's is %#x", round, g, rn.gpr[g], ri.gpr[g])
			}
		}
		if rn.flags&^AF != ri.flags&^AF {
			return fmt.Sprintf("round %d: flags %#x, the interpreter's are %#x", round, rn.flags, ri.flags)
		}
		if pair.m[0].page[4] != pair.m[1].page[4] {
			return fmt.Sprintf("round %d: the stacks differ", round)
		}
	}
	return ""
}

// A call that ends its page returns to the start of the next one.
func TestCallAtPageEnd(t *testing.T) {
	code := map[uint64][]byte{
		0xff5:  {0xb9, 3, 0, 0, 0}, // mov ecx, 3
		0xffa:  {0x90},             // nop
		0xffb:  {0xe8, 0x00, 0x08, 0, 0},
		0x1000: {0xff, 0xc9, 0x75, 0xf7, 0xf4}, // dec ecx; jnz 0xffb; hlt
		0x1800: {0x48, 0xff, 0xc0, 0xc3},       // inc rax; ret
	}
	for _, native := range []bool{false, true} {
		c, m, r := testCPU(t)
		if native {
			c.EnableNative()
			if c.eng == nil || !c.eng.ready() {
				t.Skip("executable memory unavailable")
			}
		}
		for at, b := range code {
			for j, v := range b {
				a := at + uint64(j)
				m.page[a>>12][a&4095] = v
			}
		}
		for round := range 2 {
			r.rip, r.gpr[0], r.gpr[4] = 0xff5, 0, 0x5000-8
			if ev := run(c, 1<<10); ev != gpf || r.rip != 0x1004 || r.gpr[0] != 3 {
				t.Fatalf("native %v, round %d: event %d at %#x, rax %d", native, round, ev, r.rip, r.gpr[0])
			}
		}
	}
}

// The page of a call's return address is another by the time the callee
// returns, and the kernel has flushed it: the return runs what the page has
// now, not the blocks of the page it had at the call, which the calls
// before linked the way back to.
func TestReturnAfterRemap(t *testing.T) {
	for _, native := range []bool{false, true} {
		c, m, r := mapCPU(t)
		if native {
			c.EnableNative()
			if c.eng == nil || !c.eng.ready() {
				t.Skip("executable memory unavailable")
			}
		}
		var a, b, f, stack [4096]byte
		copy(a[:], []byte{
			0xbe, 2, 0, 0, 0, // mov esi, 2
			0xe8, 0xf6, 0x0f, 0, 0, // call 0x1000
			0xff, 0xce, // dec esi
			0x75, 0xf7, // jnz back to the call
			0xf4}) // hlt
		copy(b[:], a[:10])
		copy(b[10:], []byte{0xb8, 2, 0, 0, 0, 0xf4}) // mov eax, 2; hlt
		copy(f[:], []byte{
			0x83, 0xfe, 0x01, // cmp esi, 1
			0x75, 0x02, // jne past the syscall
			0x0f, 0x05, // syscall: the test remaps page 0
			0xc3}) // ret
		m.pages[0] = &mapPage{&a, 5}
		m.pages[1] = &mapPage{&f, 5}
		m.pages[4] = &mapPage{&stack, 3}
		r.rip, r.gpr[4] = 0, 0x5000-8
		if ev := run(c, 1<<10); ev != syscall {
			t.Fatalf("native %v: event %d at %#x, not the syscall", native, ev, r.rip)
		}
		m.pages[0] = &mapPage{&b, 5}
		c.Flush(0, 0x1000)
		if ev := run(c, 1<<10); ev != gpf || r.rip != 15 || r.gpr[0] != 2 {
			t.Fatalf("native %v: event %d at %#x, rax %d: the return ran the page that was there before", native, ev, r.rip, r.gpr[0])
		}
	}
}

// The code starts again while a callee runs: the ring of calls keeps no
// way back into the code that was, and the return still gets there.
func TestReturnAfterReset(t *testing.T) {
	c, m, r := testCPU(t)
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	copy(m.page[0][:], []byte{
		0xe8, 0xfb, 0x0f, 0, 0, // call 0x1000
		0xb8, 7, 0, 0, 0, // mov eax, 7
		0xf4}) // hlt
	copy(m.page[1][:], []byte{0x0f, 0x05, 0xc3}) // syscall; ret
	r.rip, r.gpr[4] = 0, 0x5000-8
	if ev := run(c, 1<<10); ev != syscall {
		t.Fatalf("event %d at %#x, not the syscall", ev, r.rip)
	}
	ring := runtime.GOARCH == "arm64" // where translated code keeps a ring of calls
	if ring && !ringHas(c.eng, 5) {
		t.Fatal("the call is not in the ring")
	}
	c.eng.reset()
	if ring && ringHas(c.eng, 5) {
		t.Fatal("the ring kept a call into the code that started again")
	}
	if ev := run(c, 1<<10); ev != gpf || r.rip != 10 || r.gpr[0] != 7 {
		t.Fatalf("event %d at %#x, rax %d", ev, r.rip, r.gpr[0])
	}
}

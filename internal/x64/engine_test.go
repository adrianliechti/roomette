//go:build amd64 || arm64

package x64

import (
	"bytes"
	"debug/elf"
	"os"
	"testing"
)

// What the engine has to do whatever host it makes code for: charge blocks
// to the budget, yield to interrupts, see stores into code, and leave an
// instruction that faults so that it can start again.

func TestEngineCallReturnFlags(t *testing.T) {
	c, m, r := testCPU(t)
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	// CMP sets CF/PF/AF/SF. CALL must pass them into the leaf, and RET
	// must pass the result of the leaf's ADD back to the caller.
	code := []byte{
		0x48, 0x83, 0xf8, 1, // cmp rax,1
		0xe8, 5, 0, 0, 0, // call leaf
		0x0f, 0x92, 0xc2, // setb dl
		0xf4, 0x90,
		0x0f, 0x92, 0xc1, // leaf: setb cl
		0x48, 0x83, 0xc0, 1, // add rax,1
		0xc3,
	}
	copy(m.page[0][:], code)
	r.gpr[4] = 5 * 4096
	for _, input := range []uint64{0, ^uint64(0)} {
		r.rip, r.gpr[0], r.gpr[1], r.gpr[2] = 0, input, 0xaa, 0xaa
		carryIn, carryOut, flags := uint64(1), uint64(0), uint64(0x202)
		if input != 0 {
			carryIn, carryOut, flags = 0, 1, 0x202|CF|AF|ZF|PF
		}
		before := c.NativeInstructions
		if got := run(c, 128); got != gpf || r.rip != 12 || r.gpr[4] != 5*4096 || r.gpr[1] != carryIn || r.gpr[2] != carryOut || r.flags != flags || r.gpr[0] != input+1 {
			t.Fatalf("event %d rip %x regs %x flags %x", got, r.rip, r.gpr[:5], r.flags)
		}
		if n := c.NativeInstructions - before; n != 6 {
			t.Fatalf("%d instructions ran translated, want 6", n)
		}
	}
}

func TestEngineChainedBudget(t *testing.T) {
	c, m, r := testCPU(t)
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	// inc rax; jmp back. A linked loop must yield before an instruction
	// it has no budget for. The final odd instruction is interpreted.
	copy(m.page[0][:], []byte{0x48, 0xff, 0xc0, 0xeb, 0xfb})
	for _, n := range []uint64{129, 1, 80} {
		prior := le.Uint64(c.ram[32:])
		if got := run(c, n); got != EvBudget || le.Uint64(c.ram[24:]) != 0 || le.Uint64(c.ram[32:]) != prior+n {
			t.Fatalf("budget %d event %d", n, got)
		}
		total := prior + n
		if r.gpr[0] != (total+1)/2 || r.rip != 3*(total%2) {
			t.Fatalf("retired %d rax %d rip %d", total, r.gpr[0], r.rip)
		}
	}
	if c.NativeInstructions < 200 {
		t.Fatalf("only %d native instructions", c.NativeInstructions)
	}
}

type aliasMemory struct{ *testMemory }

func (m aliasMemory) UserPage(addr uint64, access uint32) []byte {
	if addr>>12 == 4 {
		return m.page[0][:]
	}
	return m.testMemory.UserPage(addr, access)
}

func TestEngineStoreThroughCodeAlias(t *testing.T) {
	c, m, r := testCPU(t)
	c.mem = aliasMemory{m}
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	// First execute the store on a data page to warm the translated block.
	// Then direct the same store through a writable alias of its own page.
	code := []byte{0xc6, 0x07, 7, 0xb8, 1, 0, 0, 0, 0xf4}
	copy(m.page[0][:], code)
	for j, dst := range []uint64{8192, 4*4096 + 4} {
		r.rip, r.gpr[7] = 0, dst
		if got := run(c, 128); got != gpf || r.rip != 8 {
			t.Fatal("store event", got, r.rip)
		}
		if want := []uint64{1, 7}[j]; r.gpr[0] != want {
			t.Fatalf("stale block: rax=%d want=%d", r.gpr[0], want)
		}
	}
	// The kernel says so when it changes what a page allows.
	m.access[0] = 1
	c.Flush(0, 4096)
	r.rip = 0
	if run(c, 128) != fault || c.access != 2 || r.rip != 0 {
		t.Fatal("lost execute permission")
	}
}

func TestEngineRestartableMemoryFault(t *testing.T) {
	c, m, r := testCPU(t)
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	copy(m.page[0][:], []byte{0x48, 0xff, 0xc1, 0x48, 0x89, 0x07, 0xf4}) // inc rcx; mov [rdi],rax
	r.gpr[7], r.gpr[0] = 3*4096-4, 0x8877665544332211
	if run(c, 128) != fault || c.addr != 3*4096 || c.access != 1 || r.rip != 3 || r.gpr[1] != 1 || le.Uint64(c.ram[24:]) != 127 || !bytes.Equal(m.page[2][4092:], []byte{0, 0, 0, 0}) {
		t.Fatal("imprecise cross-page store fault")
	}
	m.access[3] = 3
	if run(c, 128) != gpf || r.rip != 6 || le.Uint32(m.page[2][4092:]) != 0x44332211 || le.Uint32(m.page[3][:]) != 0x88776655 || r.gpr[1] != 1 {
		t.Fatal("restarted store")
	}
}

// A guest that is told of fewer features than the translator assumes runs
// on the interpreter, which refuses the ones it was not told of.
func TestEngineMaskedISA(t *testing.T) {
	c, m, r := testCPU(t)
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	copy(m.page[0][:], []byte{0xf3, 0x48, 0x0f, 0xb8, 0xc1, 0xf4}) // popcnt rax,rcx; hlt
	for _, mask := range []uint64{SupportedISA, SupportedISA &^ IsaBMI2, SupportedISA &^ IsaPOPCNT, SupportedISA} {
		c.SetISA(mask)
		r.rip, r.gpr[0], r.gpr[1] = 0, 42, 0xabcd
		before := c.NativeInstructions
		got := run(c, 128)
		translated := c.NativeInstructions - before
		switch {
		case mask&IsaPOPCNT == 0:
			if got != illegal || r.rip != 0 || r.gpr[0] != 42 || translated != 0 {
				t.Fatal("POPCNT ran without its feature")
			}
		case got != gpf || r.rip != 5 || r.gpr[0] != 10:
			t.Fatalf("mask %#x: event %d, rip %#x, rax %d", mask, got, r.rip, r.gpr[0])
		case (mask == SupportedISA) != (translated == 1):
			t.Fatalf("mask %#x: %d instructions ran translated", mask, translated)
		}
	}
}

func TestEngineV3Disabled(t *testing.T) {
	saved := SupportedISA
	SupportedISA = baseISA // x86-64-v2
	t.Cleanup(func() { SupportedISA = saved })
	c, m, r := testCPU(t)
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	// BLSR is still available. VZEROUPPER must fault before clearing YMM0.
	copy(m.page[0][:], []byte{0xc4, 0xe2, 0xf8, 0xf3, 0xc9, 0xc5, 0xf8, 0x77, 0xf4})
	r.gpr[1], r.zmm[0][16] = 7, 0xab
	if ev := run(c, 128); ev != illegal || r.rip != 5 || r.gpr[0] != 6 || r.zmm[0][16] != 0xab || c.NativeInstructions != 1 {
		t.Fatalf("event %d, RIP %#x, RAX %#x, YMM0 %x, %d translated", ev, r.rip, r.gpr[0], r.zmm[0], c.NativeInstructions)
	}
}

func TestEngineBEXTR(t *testing.T) {
	c, m, r := testCPU(t)
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	const src = 0x8123456789abcdef
	le.PutUint64(m.page[2][:], src)
	for k, tc := range []struct {
		vex, modrm byte
		ctrl, want uint64
	}{
		{0x70, 0xc0, 0x2000, 0x89abcdef}, // 32-bit destination also clears the high bits
		{0x70, 0xc0, 0xff20, 0},          // start at the width
		{0xf0, 0xc8, 0x2020, 0x81234567}, // destination aliases RCX, the control
		{0xf0, 0xc0, 0xff3f, 1},          // clamp length at the end of the source
		{0xf0, 0xc0, 0xff40, 0},
		{0xf0, 0xc0, 0x003f, 0},        // zero length
		{0xf0, 0x07, 0x12340808, 0xcd}, // memory source, upper control bits ignored
	} {
		at := k * 16
		copy(m.page[0][at:], []byte{0xc4, 0xe2, tc.vex, 0xf7, tc.modrm, 0xf4})
		r.rip, r.gpr[0], r.gpr[1], r.gpr[7] = uint64(at), src, tc.ctrl, 0x2000
		r.flags = 0x202 | CF | OF | ZF
		before := c.NativeInstructions
		ev := run(c, 128)
		got := r.gpr[tc.modrm>>3&7]
		if ev != gpf || r.rip != uint64(at+5) || got != tc.want || r.flags&(CF|OF|ZF) != flag(tc.want == 0, ZF) || c.NativeInstructions != before+1 {
			t.Fatalf("BEXTR %x/%x control %#x: event %d, RIP %#x, got %#x, flags %#x, %d translated",
				tc.vex, tc.modrm, tc.ctrl, ev, r.rip, got, r.flags, c.NativeInstructions-before)
		}
	}
	// A fault fetching the source precedes changes to the destination or flags.
	exactFlags(t, true)
	copy(m.page[0][0x100:], []byte{0xc4, 0xe2, 0xf0, 0xf7, 0x07, 0xf4})
	r.rip, r.gpr[0], r.gpr[1], r.gpr[7] = 0x100, src, 0x0808, 0x5000
	r.flags = 0x202 | CF | OF
	if ev := run(c, 128); ev != fault || c.addr != 0x5000 || c.access != 0 || r.rip != 0x100 || r.gpr[0] != src || r.flags != 0x202|CF|OF {
		t.Fatalf("faulting BEXTR: event %d at %#x, RIP %#x, RAX %#x, flags %#x", ev, c.addr, r.rip, r.gpr[0], r.flags)
	}
}

// Raise an IRQ while the first load in a linked loop fills its TLB entry.
type irqMemory struct {
	*testMemory
	pending []byte
}

func (m irqMemory) UserPage(addr uint64, access uint32) []byte {
	if addr == 8192 && access == 0 {
		le.PutUint32(m.pending, 1)
	}
	return m.testMemory.UserPage(addr, access)
}

func TestEngineChainedInterrupt(t *testing.T) {
	c, m, r := testCPU(t)
	c.mem = irqMemory{m, c.ram[64:68]}
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	le.PutUint64(c.ram[16:], 64)
	r.gpr[6] = 8192
	copy(m.page[0][:], []byte{0x8b, 0x06, 0xeb, 0xfc}) // mov eax,[rsi]; jmp back
	if got := run(c, 128); got != interrupt || r.rip != 0 || c.NativeInstructions != 2 || le.Uint64(c.ram[24:]) != 126 {
		t.Fatalf("event %d rip %x native %d budget %d", got, r.rip, c.NativeInstructions, le.Uint64(c.ram[24:]))
	}
}

func TestEngineWordLeaveAtPageEnd(t *testing.T) {
	c, m, r := testCPU(t)
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	copy(m.page[0][:], []byte{0x66, 0xc9, 0xf4})
	m.access[3] = 0
	le.PutUint16(m.page[2][4094:], 0x1234)
	r.gpr[5] = 3*4096 - 2
	if ev := run(c, 128); ev != gpf || r.rip != 2 || r.gpr[4] != 3*4096 || r.gpr[5] != 0x1234 {
		t.Fatalf("event %d, rip %#x, rsp %#x, rbp %#x", ev, r.rip, r.gpr[4], r.gpr[5])
	}
}

// farMemory has one page more, a gigabyte above the stack's: the two have
// the same place in the engine's table of pages.
type farMemory struct{ *testMemory }

func (m farMemory) UserPage(addr uint64, access uint32) []byte {
	if addr>>12 == 1<<18+4 {
		return m.page[2][:]
	}
	return m.testMemory.UserPage(addr, access)
}

// An instruction with two addresses needs both of their pages. Where the
// table has one place for the two, filling in the one takes the other out.
func TestEngineTwoPagesOnePlace(t *testing.T) {
	c, m, r := testCPU(t)
	c.mem = farMemory{m}
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	copy(m.page[0][:], []byte{
		0xff, 0x30, // push [rax]
		0x8f, 0x40, 0x08, // pop [rax+8]
		0xff, 0x10, // call [rax], which is the pop below
		0xf4, 0x90,
		0x59,             // pop rcx
		0xb9, 2, 0, 0, 0, // mov ecx,2
		0xbf, 0x00, 0x4e, 0, 0, // mov edi,0x4e00
		0x48, 0x89, 0xc6, // mov rsi,rax
		0xf3, 0x48, 0xa5, // rep movsq
		0xf4,
	})
	const far = 1<<30 + 0x4010
	le.PutUint64(m.page[2][0x10:], 9)
	for range 3 {
		clear(m.page[4][:])
		le.PutUint64(m.page[2][0x18:], 0)
		r.rip, r.gpr[0], r.gpr[4] = 0, far, 0x4f00
		if ev := run(c, 1000); ev != gpf || r.rip != 0x1a || r.gpr[4] != 0x4f00 || r.gpr[1] != 0 || r.gpr[6] != far+16 || r.gpr[7] != 0x4e10 {
			t.Fatalf("event %d, rip %#x, rsp %#x, rcx %#x, rsi %#x, rdi %#x", ev, r.rip, r.gpr[4], r.gpr[1], r.gpr[6], r.gpr[7])
		}
		if le.Uint64(m.page[2][0x18:]) != 9 || le.Uint64(m.page[4][0xe00:]) != 9 || le.Uint64(m.page[4][0xe08:]) != 9 || le.Uint64(m.page[4][0xef8:]) != 7 {
			t.Fatal("the instructions with two addresses left other memory than they should")
		}
	}
	if c.NativeInstructions == 0 {
		t.Fatal("nothing ran translated")
	}
}

// Addresses at the ends of the address space and of the engine's table:
// an access there is a fault or the interpreter's, whatever the table has
// in the entry that the address picks, and never a hit on an empty entry.
func TestEngineEdgeAddresses(t *testing.T) {
	code := []byte{
		0x8a, 0x03, // mov al,[rbx]
		0x48, 0x8b, 0x0b, // mov rcx,[rbx]
		0x0f, 0x10, 0x03, // movups xmm0,[rbx]
		0x48, 0x89, 0x13, // mov [rbx],rdx
		0xf4,
	}
	starts := []uint64{0, 2, 5, 8}
	var addresses []uint64
	for _, page := range []uint64{0, 1, 1 << 18, 1<<18 - 1, 1<<18 + 1, 1<<35 - 1, 1<<51 - 1, 1 << 51, 1<<52 - 1} {
		for _, off := range []uint64{0, 1, 0xff0, 0xff1, 0xff9, 0xfff} {
			addresses = append(addresses, page<<12|off)
		}
	}
	for _, va := range addresses {
		for _, start := range starts {
			var events [2]uint64
			var frames [2]registers
			for native := range 2 {
				c, m, r := testCPU(t)
				if native == 1 {
					c.EnableNative()
					if c.eng == nil || !c.eng.ready() {
						t.Skip("executable memory unavailable")
					}
				}
				copy(m.page[0][:], code)
				m.page[0][start+3] = 0xf4 // one instruction, then the end
				if start == 0 {
					m.page[0][2] = 0xf4
				}
				// Twice: the second time the table has what the first
				// left in it.
				for range 2 {
					r.rip, r.gpr[3], r.gpr[2] = start, va, 0x1122334455667788
					events[native] = run(c, 100)
				}
				frames[native] = *r
				c.Close()
			}
			if events[0] != events[1] || frames[0] != frames[1] {
				t.Fatalf("address %#x, instruction at %d: event %d, rip %#x; the interpreter's are %d, %#x",
					va, start, events[1], frames[1].rip, events[0], frames[0].rip)
			}
		}
	}
}

// Code on the stack, written and written again through the stack pointer:
// a store that the stack pointer leads to is one that the engine has to
// see like any other, once code has run from the stack's page.
func TestEngineCodeOnStack(t *testing.T) {
	c, m, r := testCPU(t)
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	m.access[4] = 7
	returns := func(v byte) []byte { // mov rax, the bytes of "mov eax,v; ret"
		return []byte{0x48, 0xb8, 0xb8, v, 0, 0, 0, 0xc3, 0x90, 0x90}
	}
	var code []byte
	code = append(code, returns(1)...)
	code = append(code, 0x50, 0xff, 0xd4, 0x89, 0xc3) // push rax; call rsp; mov ebx,eax
	code = append(code, returns(2)...)
	code = append(code, 0x48, 0x89, 0x04, 0x24, 0xff, 0xd4, 0x89, 0xc1) // mov [rsp],rax; call rsp; mov ecx,eax
	code = append(code, returns(3)...)
	code = append(code, 0x48, 0x89, 0x04, 0x24, 0xff, 0xd4, 0x89, 0xc2) // mov [rsp],rax; call rsp; mov edx,eax
	code = append(code, 0xf4)
	copy(m.page[0][:], code)
	for round := range 4 {
		r.rip, r.gpr[4], r.gpr[3], r.gpr[1], r.gpr[2] = 0, 0x4f00, 0, 0, 0
		if ev := run(c, 1000); ev != gpf || r.rip != uint64(len(code)-1) || r.gpr[4] != 0x4ef8 || r.gpr[3] != 1 || r.gpr[1] != 2 || r.gpr[2] != 3 {
			t.Fatalf("round %d: event %d, rip %#x, rsp %#x; the code on the stack returned %d, %d and %d",
				round, ev, r.rip, r.gpr[4], r.gpr[3], r.gpr[1], r.gpr[2])
		}
	}
	if c.NativeInstructions == 0 {
		t.Fatal("nothing ran translated")
	}
}

func TestEngineJoinsBlocks(t *testing.T) {
	c, m, r := testCPU(t)
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	// Code that runs into a place which something jumped to before goes
	// on in the block made then: it is not translated a second time.
	copy(m.page[0][:], []byte{
		0x48, 0xff, 0xc0, // inc rax
		0x48, 0xff, 0xc0, // inc rax
		0x48, 0xff, 0xc3, // 6: inc rbx
		0x48, 0xff, 0xc3, // inc rbx
		0xf4,
	})
	r.rip = 6
	if got := run(c, 128); got != gpf || r.rip != 12 || r.gpr[0] != 0 || r.gpr[3] != 2 {
		t.Fatalf("from the middle: event %d rip %d rax %d rbx %d", got, r.rip, r.gpr[0], r.gpr[3])
	}
	r.rip = 0
	if got := run(c, 128); got != gpf || r.rip != 12 || r.gpr[0] != 2 || r.gpr[3] != 4 {
		t.Fatalf("from the start: event %d rip %d rax %d rbx %d", got, r.rip, r.gpr[0], r.gpr[3])
	}
	if s := c.Translated(); s.Blocks != 2 || s.Insts != 4 || c.NativeInstructions != 6 {
		t.Fatalf("%d blocks of %d instructions, %d of them ran", s.Blocks, s.Insts, c.NativeInstructions)
	}
	// The budget counts across the two: the last instruction that it
	// covers is the second block's first, and the interpreter's.
	r.rip = 0
	if got := run(c, 3); got != EvBudget || r.rip != 9 || r.gpr[0] != 4 || r.gpr[3] != 5 {
		t.Fatalf("with a budget of three: event %d rip %d rax %d rbx %d", got, r.rip, r.gpr[0], r.gpr[3])
	}
}

// textMemory has the text of a program as executable pages from address 0.
type textMemory struct{ text []byte }

func (*textMemory) SetAddressSpace(uint64, uint64) {}
func (m *textMemory) UserPage(addr uint64, access uint32) []byte {
	if at := addr &^ 4095; access == 2 && at+4096 <= uint64(len(m.text)) {
		return m.text[at : at+4096 : at+4096]
	}
	return nil
}

// BenchmarkTranslate makes the blocks of a real program: of the text of the
// x86-64 ELF executable that ROOMETTE_BENCH_ELF names, one block after the
// other, as if every one of them ran once.
func BenchmarkTranslate(b *testing.B) {
	path := os.Getenv("ROOMETTE_BENCH_ELF")
	if path == "" {
		b.Skip("ROOMETTE_BENCH_ELF names no x86-64 executable")
	}
	f, err := elf.Open(path)
	if err != nil {
		b.Fatal(err)
	}
	section := f.Section(".text")
	if f.Machine != elf.EM_X86_64 || section == nil {
		b.Fatal("not an x86-64 executable with a .text section")
	}
	text, err := section.Data()
	f.Close()
	if err != nil {
		b.Fatal(err)
	}
	text = text[:len(text)&^4095]
	c := New(make([]byte, 4096), &textMemory{text})
	defer c.Close()
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		b.Skip("executable memory unavailable")
	}
	e := c.eng
	var blocks, instructions int
	for b.Loop() {
		// As a program that starts: nothing decoded before.
		c.memo = nil
		e.reset()
		e.space(0, 0)
		for pc := uint64(0); pc < uint64(len(text)); {
			block, _ := e.find(pc)
			if block == nil {
				break
			}
			blocks++
			instructions += block.n
			pc += uint64(max(int(block.span), 1))
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(max(instructions, 1)), "ns/instruction")
	b.ReportMetric(float64(instructions)/float64(max(blocks, 1)), "instructions/block")
}

// A page that another CPU of the guest stores into without anyone's
// hearing of it: the translator compares a block with the page each time
// before it runs the block, and nothing leads to the block but that, until
// it may keep the page's code as it is.
func TestEngineCodeThatAnotherCPUStoresInto(t *testing.T) {
	c, m, r := testCPU(t)
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	keep, asked := false, 0
	c.Watch(nil, func(page []byte) bool { asked++; return keep }, nil, nil)
	call := func(what string, want uint64) {
		t.Helper()
		r.rip = 0
		before := c.NativeInstructions
		if ev := run(c, 128); ev != gpf || r.rip != 5 || r.gpr[0] != want || c.NativeInstructions != before+1 {
			t.Fatalf("%s: event %d, RIP %#x, RAX %d, %d translated", what, ev, r.rip, r.gpr[0], c.NativeInstructions-before)
		}
	}
	cached := func() bool {
		j := &c.eng.st.jc[jcIndex(0)]
		return j.host != 0 && j.neg == 0
	}

	copy(m.page[0][:], []byte{0xb8, 1, 0, 0, 0, 0xf4}) // mov eax, 1; hlt
	call("the code", 1)
	pg := c.eng.views[key(m.page[0][:])]
	if pg == nil || !pg.loose || asked == 0 {
		t.Fatalf("the page of the code: %+v, asked %d times", pg, asked)
	}
	f := pg.pg.block(0)
	if f == nil || f.entry == 0 || cached() {
		t.Fatalf("block %+v, in the jump cache: %v", f, cached())
	}
	call("the same code", 1)
	if pg.pg.block(0) != f {
		t.Error("the block was made again")
	}
	// The other CPU stores, and says nothing.
	for value := byte(2); value < 5; value++ {
		m.page[0][1] = value
		call("after the other CPU's store", uint64(value))
		if cached() || !pg.loose {
			t.Fatalf("after store %d: in the jump cache %v, loose %v", value, cached(), pg.loose)
		}
	}
	// It stores through its translator again: the code is kept as it is.
	keep = true
	call("once the page is kept", 4)
	if pg.loose || !cached() {
		t.Errorf("loose %v, in the jump cache %v", pg.loose, cached())
	}
}

// Another CPU of the guest stored into a page, and says so afterwards: the
// translator goes on running its code from the page as it is, if none of
// that code is of bytes that changed.
func TestEngineChangedBesideCode(t *testing.T) {
	c, m, r := testCPU(t)
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	call := func(what string, want uint64) {
		t.Helper()
		r.rip = 0
		if ev := run(c, 128); ev != gpf || r.rip != 5 || r.gpr[0] != want {
			t.Fatalf("%s: event %d, RIP %#x, RAX %d", what, ev, r.rip, r.gpr[0])
		}
	}
	page := m.page[0][:]
	copy(page, []byte{0xb8, 1, 0, 0, 0, 0xf4}) // mov eax, 1; hlt
	call("the code", 1)
	pg := c.eng.views[key(page)]
	f := pg.pg.block(0)
	if !c.Changed(page) {
		t.Error("a page that did not change is not kept")
	}
	// New code beside it.
	copy(page[0x100:], []byte{0xb8, 2, 0, 0, 0, 0xf4})
	if !c.Changed(page) || pg.loose || pg.pg.block(0) != f || !bytes.Equal(pg.pg.was, page) {
		t.Errorf("new code beside the translator's: loose %v, the block is the same: %v", pg.loose, pg.pg.block(0) == f)
	}
	compares := c.eng.stats.Compares
	call("after code was written beside it", 1)
	if c.eng.stats.Compares != compares {
		t.Error("the page was compared again")
	}
	// The code itself.
	page[1] = 9
	if c.Changed(page) || !pg.loose {
		t.Errorf("code of the translator's changed: loose %v", pg.loose)
	}
	call("after its code changed", 9)
	if pg.pg.block(0) == f {
		t.Error("the block of the code that changed is still there")
	}
}

// A SYSCALL after translated code is the engine's to run (exitDesc.syscall):
// it leaves what the interpreter does, with the flags of an addition and of
// a subtraction in R11.
func TestEngineSyscallExit(t *testing.T) {
	c, m, r := testCPU(t)
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	ref, refMem, refRegs := testCPU(t)
	code := []byte{
		0x48, 0x01, 0xd8, // add rax, rbx
		0x0f, 0x05, // syscall
		0x48, 0x83, 0xe8, 0x01, // sub rax, 1
		0x0f, 0x05, // syscall
		0xeb, 0xf3, // jmp 0
	}
	copy(m.page[0][:], code)
	copy(refMem.page[0][:], code)
	for _, in := range [][2]uint64{{0, 0}, {^uint64(0), 1}, {1<<63 - 1, 1}, {0xf, 1}, {1, 2}, {1 << 63, 1 << 63}, {0x7e, 0x0f}} {
		for _, x := range []*registers{r, refRegs} {
			x.rip, x.gpr[0], x.gpr[3] = 0, in[0], in[1]
		}
		for i := range 6 {
			got, want := run(c, 1000), run(ref, 1000)
			if got != syscall || want != syscall || *r != *refRegs || !bytes.Equal(c.ram[24:64], ref.ram[24:64]) {
				t.Fatalf("%x, event %d: %d rip %#x rcx %#x r11 %#x rax %#x, want %d rip %#x rcx %#x r11 %#x rax %#x",
					in, i, got, r.rip, r.gpr[1], r.gpr[11], r.gpr[0], want, refRegs.rip, refRegs.gpr[1], refRegs.gpr[11], refRegs.gpr[0])
			}
		}
	}
	if c.eng.stats.Syscalls == 0 {
		t.Fatal("no SYSCALL ran in the engine")
	}
}

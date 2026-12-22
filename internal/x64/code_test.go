//go:build amd64 || arm64

package x64

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

// sharedCPUs makes n CPUs of one guest, on one memory, whose translators
// run one Code. Each has a stack of its own in page 2.
func sharedCPUs(t *testing.T, n int) ([]*CPU, *testMemory, *Code) {
	t.Helper()
	m := &testMemory{}
	m.access = [5]uint8{5, 5, 3, 1, 3}
	code := NewCode(true)
	cpus := make([]*CPU, n)
	for k := range cpus {
		c := New(make([]byte, 4096), m)
		c.Share()
		c.ShareCode(code)
		c.EnableNative()
		if c.eng == nil || !c.eng.ready() {
			t.Skip("executable memory unavailable")
		}
		t.Cleanup(c.Close)
		r := c.frame(128)
		r.flags, r.fpuCW, r.fpuTW, r.mxcsr, r.xcr0 = 0x202, 0x37f, 0xffff, 0x1f80, taskXCR0()
		r.gpr[4] = 0x2000 + 0x200*uint64(k+1) // RSP
		cpus[k] = c
	}
	return cpus, m, code
}

// calls is code for page 0 that calls the function at 0x1000 two hundred
// times, and stops at the HLT at its end.
var calls = []byte{
	0xb9, 200, 0, 0, 0, // mov ecx, 200
	0xe8, 0xf6, 0x0f, 0, 0, // loop: call 0x1000
	0xff, 0xc9, // dec ecx
	0x75, 0xf7, // jnz loop
	0xf4} // hlt

const callsEnd = 14

// setFunction makes the function at 0x1000 return value in EAX.
func setFunction(m *testMemory, value uint32) {
	copy(m.page[1][:], []byte{0xb8, byte(value), byte(value >> 8), byte(value >> 16), byte(value >> 24), 0xc3})
}

// runCalls runs calls on c and returns EAX.
func runCalls(t *testing.T, c *CPU) uint64 {
	t.Helper()
	r := c.frame(128)
	r.rip = 0
	if ev := run(c, 1<<16); ev != gpf || r.rip != callsEnd {
		t.Fatalf("event %d, RIP %#x", ev, r.rip)
	}
	return r.gpr[0]
}

// A physical page P at two guest pages, V1 and V2, each followed by a
// different page, as in TestEngineTailAtAlias, on two CPUs: the first one
// looked at P at V1 before the second made a block at V2 whose last
// instruction ends in the page after, and a jump of P to it. At V1, the
// first CPU takes the jump to an instruction that ends in another page.
func TestSharedCodeTailAtAlias(t *testing.T) {
	m := &mapMemory{pages: map[uint64]*mapPage{}}
	code := NewCode(true)
	var cpus [2]*CPU
	for k := range cpus {
		c := New(make([]byte, 4096), m)
		c.Share()
		c.ShareCode(code)
		c.EnableNative()
		if c.eng == nil || !c.eng.ready() {
			t.Skip("executable memory unavailable")
		}
		t.Cleanup(c.Close)
		r := c.frame(128)
		r.flags, r.fpuCW, r.fpuTW, r.mxcsr, r.xcr0 = 0x202, 0x37f, 0xffff, 0x1f80, taskXCR0()
		cpus[k] = c
	}
	var p, q1, q2 [4096]byte
	const v1, v2 = 0x10, 0x20
	m.pages[v1] = &mapPage{&p, 5}
	m.pages[v1+1] = &mapPage{&q1, 5}
	m.pages[v2] = &mapPage{&p, 5}
	m.pages[v2+1] = &mapPage{&q2, 5}
	p[0] = 0xf4                     // hlt
	p[0xff0], p[0xff1] = 0xeb, 0x0c // jmp 0xffe
	p[0xffe], p[0xfff] = 0x48, 0xff
	q1[0], q1[1] = 0xc3, 0xf4 // ...inc rbx; hlt
	q2[0], q2[1] = 0xc0, 0xf4 // ...inc rax; hlt
	call := func(c *CPU, at uint64) (rax, rbx uint64) {
		t.Helper()
		r := c.frame(128)
		r.rip, r.gpr[0], r.gpr[3] = at, 0, 0
		if ev := run(c, 128); ev != gpf {
			t.Fatalf("event %d at %#x", ev, r.rip)
		}
		return r.gpr[0], r.gpr[3]
	}
	call(cpus[0], v1<<12)
	for range 3 {
		if rax, rbx := call(cpus[1], v2<<12|0xff0); rax != 1 || rbx != 0 {
			t.Fatalf("at V2: rax %d rbx %d", rax, rbx)
		}
	}
	if rax, rbx := call(cpus[0], v1<<12|0xff0); rax != 0 || rbx != 1 {
		t.Errorf("at V1 on the other CPU: rax %d rbx %d (want rax 0, rbx 1)", rax, rbx)
	}
}

// What one CPU translated, the others run as it is.
func TestSharedCode(t *testing.T) {
	cpus, m, _ := sharedCPUs(t, 3)
	copy(m.page[0][:], calls)
	setFunction(m, 7)
	for k, c := range cpus {
		if got := runCalls(t, c); got != 7 {
			t.Errorf("CPU %d: EAX %d", k, got)
		}
		if blocks := c.eng.stats.Blocks; (k == 0) != (blocks != 0) {
			t.Errorf("CPU %d made %d blocks", k, blocks)
		}
	}
}

// An engine of code that several run takes the blocks of a page for its
// jump cache under the code's lock, and puts them there after it let go
// (led): not if it took the page out of the jump cache in between.
func TestSharedCodeLead(t *testing.T) {
	cpus, m, _ := sharedCPUs(t, 2)
	copy(m.page[0][:], calls)
	setFunction(m, 7)
	for _, c := range cpus {
		runCalls(t, c)
	}
	e := cpus[1].eng
	v := e.views[key(m.page[0][:])]
	if v == nil || len(v.pg.far) == 0 {
		t.Fatal("no block in the page that far code leads to")
	}
	listed := func() (n int) {
		for _, b := range v.pg.far {
			pc := uint64(b.off)
			if j := &e.st.jc[jcIndex(pc)]; j.host != 0 && -j.neg == pc {
				n++
			}
		}
		return n
	}
	e.unseen(v)
	v.note(0)
	e.lead(v, 0)
	if n := listed(); n != 0 {
		t.Fatalf("lead put %d blocks in the jump cache", n)
	}
	e.led()
	if n := listed(); n != len(v.pg.far) {
		t.Fatalf("led put %d of %d blocks in the jump cache", n, len(v.pg.far))
	}
	e.unseen(v)
	v.note(0)
	e.lead(v, 0)
	e.unseen(v)
	e.led()
	if n := listed(); n != 0 {
		t.Errorf("led put %d blocks of a page that went out of the jump cache", n)
	}
}

// A CPU that hears of a store into code after another CPU dropped the
// blocks that it changed does not run them, though the page has by then
// what the blocks that are left were made from. Nor does it make the new
// block again.
func TestSharedCodeChanged(t *testing.T) {
	cpus, m, _ := sharedCPUs(t, 2)
	a, b := cpus[0], cpus[1]
	copy(m.page[0][:], calls)
	setFunction(m, 1)
	if runCalls(t, a) != 1 || runCalls(t, b) != 1 {
		t.Fatal("the function returned another value")
	}
	page := m.page[1][:]
	f := a.eng.views[key(page)].pg.block(0)
	if f == nil || b.eng.views[key(page)].pg.block(0) != f || b.eng.stats.Blocks != 0 {
		t.Fatalf("the second CPU made %d blocks", b.eng.stats.Blocks)
	}

	// A third CPU stores into the function, and says so afterwards.
	setFunction(m, 9)
	if b.Changed(page) {
		t.Error("the second CPU keeps code that changed")
	}
	if got := runCalls(t, b); got != 9 {
		t.Errorf("the second CPU after the store: EAX %d", got)
	}
	if !f.dropped {
		t.Error("the block of the code that changed is still there")
	}
	blocks := a.eng.stats.Blocks
	if a.Changed(page) {
		t.Error("the first CPU keeps a block that the second one dropped")
	}
	if got := runCalls(t, a); got != 9 {
		t.Errorf("the first CPU after the store: EAX %d", got)
	}
	if a.eng.stats.Blocks != blocks || a.eng.views[key(page)].pg.block(0) != b.eng.views[key(page)].pg.block(0) {
		t.Error("the first CPU made the new block again")
	}
}

// While another CPU's translated code stores into a page unheard, no jump
// goes straight from one block of the page to another: the CPUs that run
// the page's code as they found it would take it too.
func TestSharedCodeOpened(t *testing.T) {
	cpus, m, code := sharedCPUs(t, 2)
	a, b := cpus[0], cpus[1]
	open := false
	for _, c := range cpus {
		c.Linkable(func([]byte) bool { return open })
	}
	copy(m.page[0][:], calls)
	setFunction(m, 3)
	runCalls(t, a)
	pg := code.pages[key(m.page[0][:])]
	if pg == nil || len(pg.links) == 0 {
		t.Fatal("no jump goes straight to a block of the page")
	}
	open = true
	b.Opened(m.page[0][:])
	if len(pg.links) != 0 {
		t.Fatalf("%d jumps still go straight to a block of the page", len(pg.links))
	}
	for k, c := range cpus {
		if got := runCalls(t, c); got != 3 {
			t.Errorf("CPU %d while the page is open: EAX %d", k, got)
		}
	}
	if len(pg.links) != 0 {
		t.Errorf("%d jumps were linked while the page is open", len(pg.links))
	}
	open = false
	runCalls(t, b)
	if len(pg.links) == 0 {
		t.Error("no jump was linked again once the page was closed")
	}
}

// Code that fills up starts again once no CPU runs it, and each translator
// forgets what it knew of it before it runs again.
func TestSharedCodeReset(t *testing.T) {
	cpus, m, code := sharedCPUs(t, 2)
	copy(m.page[0][:], calls)
	setFunction(m, 5)
	for _, c := range cpus {
		runCalls(t, c)
	}
	// Room for less than the code spares, at a place aligned for any
	// host's instructions.
	if segmented {
		code.next = len(code.code) - code.spare() + 16
	} else {
		code.pos = len(code.code) - code.spare() + 16
	}
	setFunction(m, 6)
	cpus[0].Changed(m.page[1][:])
	if got := runCalls(t, cpus[0]); got != 6 {
		t.Fatalf("EAX %d", got)
	}
	if !code.Full() {
		t.Fatal("code with less room than it spares is not full")
	}
	code.Reset()
	if code.Full() || code.pos != code.stubs {
		t.Fatal("the code did not start again")
	}
	before := cpus[1].eng.stats.Blocks
	for k, c := range cpus {
		if got := runCalls(t, c); got != 6 {
			t.Errorf("CPU %d after the code started again: EAX %d", k, got)
		}
		if c.eng.stats.Resets != 1 {
			t.Errorf("CPU %d counted %d resets", k, c.eng.stats.Resets)
		}
	}
	if cpus[1].eng.stats.Blocks != before {
		t.Error("the second CPU made blocks that the first one made again")
	}
}

// Several CPUs run code that one of them changes, each on a goroutine of its
// own: they make blocks, find them, jump straight to them and drop them at
// once. Each hears of the change before it runs again, as it would be asked
// to, and runs what the code is then. With -race, this checks that what
// they share they share under the code's lock.
func TestSharedCodeConcurrent(t *testing.T) {
	const n = 4
	cpus, m, _ := sharedCPUs(t, n)
	copy(m.page[0][:], calls)
	setFunction(m, 0)
	page := m.page[1][:]
	var (
		code    sync.RWMutex // held to write the code, and to run it
		version atomic.Uint32
		ran     atomic.Int64 // rounds that the CPUs ran
		left    atomic.Int32 // CPUs that still run
		wg      sync.WaitGroup
	)
	left.Store(n)
	rounds := 200
	if testing.Short() {
		rounds = 50
	}
	for k, c := range cpus {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer left.Add(-1)
			r := c.frame(128)
			heard := uint32(0)
			for range rounds {
				code.RLock()
				v := version.Load()
				if v != heard {
					c.Changed(page)
					heard = v
				}
				r.rip = 0
				ev := run(c, 1<<16)
				rip, got := r.rip, r.gpr[0]
				code.RUnlock()
				ran.Add(1)
				if ev != gpf || rip != callsEnd || got != uint64(v) {
					t.Errorf("CPU %d: event %d at %#x, EAX %d after version %d", k, ev, rip, got, v)
					return
				}
			}
		}()
	}
	// A new version once each CPU may have run the last one.
	for v := uint32(1); v <= uint32(rounds/4); v++ {
		for ran.Load() < int64(v-1)*n && left.Load() == n {
			runtime.Gosched()
		}
		code.Lock()
		setFunction(m, v)
		version.Store(v)
		code.Unlock()
	}
	wg.Wait()
	var blocks uint64
	for _, c := range cpus {
		blocks += c.eng.stats.Blocks
	}
	t.Logf("%d blocks made by %d CPUs", blocks, n)
}

// The paths of blocks and their stubs take new segments as they fill, each
// part its own: a part that fills takes neither the other's room nor all
// that is left, whether the stubs are a small part of the code or most of
// it.
func TestCodeSegments(t *testing.T) {
	if !segmented {
		t.Skip("the stubs stay next to their blocks")
	}
	for _, size := range [][2]int{{1000, 200}, {400, 600}} {
		c := &Code{code: make([]byte, 64<<20)}
		c.layout()
		placed := 0
		for c.reserve(size[0], size[1]) {
			c.pos += size[0]
			c.cold += size[1]
			placed += size[0] + size[1]
		}
		if used := c.next - c.stubs; placed < used*9/10 {
			t.Errorf("blocks of %d and %d bytes: %d of the %d bytes of segments used", size[0], size[1], placed, used)
		}
		// Both parts may need a new segment for the last block.
		if left := len(c.code) - c.next; left >= 2*c.segment {
			t.Errorf("blocks of %d and %d bytes: %d bytes left, two segments", size[0], size[1], left)
		}
	}
}

// The jump cache of an address space that comes to a page takes the blocks
// that something else than the page's own branches led to, and none that
// was dropped.
func TestFarBlocks(t *testing.T) {
	c, m, r := testCPU(t)
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	defer c.Close()
	copy(m.page[0][:], []byte{
		0xb8, 1, 0, 0, 0, // mov eax, 1
		0x85, 0xc0, // test eax, eax
		0x75, 1, // jnz over the hlt
		0xf4,             // hlt
		0x83, 0xc0, 0x01, // add eax, 1
		0xf4}) // hlt
	r.rip = 0
	if ev := run(c, 1<<10); ev != gpf || r.rip != 13 || r.gpr[0] != 2 {
		t.Fatalf("event %d at %#x, rax %d", ev, r.rip, r.gpr[0])
	}
	e := c.eng
	pg := e.views[key(m.page[0][:])].pg
	if pg.block(10) == nil || pg.block(10).far {
		t.Fatal("the branch's target has no block, or is taken for one that far code leads to")
	}
	if len(pg.far) != 1 || pg.far[0].b != pg.block(0) || pg.far[0].entry != pg.block(0).entry {
		t.Fatalf("the page has %d blocks that far code leads to, not the first one", len(pg.far))
	}
	// A jump that comes from elsewhere makes it one, in an address space
	// that does not have it yet.
	e.forgetCode()
	r.rip = 10
	if ev := run(c, 1<<10); ev != gpf || len(pg.far) != 2 {
		t.Fatalf("event %d: %d blocks that far code leads to, not 2", ev, len(pg.far))
	}
	// Other bytes for the second block: the first stays.
	m.page[0][12] = 2
	e.lock()
	e.revalidate(e.views[key(m.page[0][:])])
	e.unlock()
	if len(pg.far) != 1 || pg.far[0].b.off != 0 {
		t.Fatalf("%d blocks that far code leads to after one was dropped", len(pg.far))
	}
}

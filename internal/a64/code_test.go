//go:build arm64 || amd64

package a64

import (
	"encoding/binary"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

// sharedMachines makes n machines on one memory, whose engines run one
// Code. They have the registers of the first, and its page tables, which
// only the first maps pages in.
func sharedMachines(t *testing.T, n int) []*machine {
	t.Helper()
	first := newMachine(t)
	code, err := NewCode(1<<20, true)
	if err != nil {
		t.Fatal(err)
	}
	ms := make([]*machine, n)
	for i := range ms {
		e := NewWith(first.ram, code)
		t.Cleanup(e.Close)
		e.Stats.Steps = map[uint32]uint64{}
		ms[i] = &machine{t: t, ram: first.ram, e: e}
	}
	ms[0].next = first.next
	return ms
}

// counting is a loop of the code page that adds 1 to x0 a thousand times
// by a call: blocks that branch to each other in the page.
var counting = []uint32{
	0xd2800000, // mov x0, #0
	0xd2807d01, // mov x1, #1000
	0x94000004, // loop: bl f
	0xf1000421, // subs x1, x1, #1
	0x54ffffc1, // b.ne loop
	svc,
	0x91000400, // f: add x0, x0, #1
	ret}

// What one CPU translated, the others run as it is.
func TestSharedCode(t *testing.T) {
	ms := sharedMachines(t, 3)
	for i, m := range ms {
		m.run(counting...)
		m.want("x0", m.reg(0), 1000)
		if blocks := m.e.Stats.Blocks; (i == 0) != (blocks != 0) {
			t.Errorf("CPU %d made %d blocks", i, blocks)
		}
	}
}

// A CPU that hears of a store into code after another CPU dropped the
// blocks that it changed does not run them, though the page has by then
// what the blocks that are left were made from. Nor does it make the new
// block again.
func TestSharedCodeChanged(t *testing.T) {
	ms := sharedMachines(t, 2)
	a, b := ms[0], ms[1]
	a.mapPage(jitVA, pteR|pteW|pteX|pteD)
	call := func(m *machine) uint64 {
		m.code(codeVA, movX9Jit, 0xd63f0120, svc) // blr x9
		m.start(codeVA)
		return m.reg(0)
	}
	a.code(jitVA, 0xd2800020, ret) // f: mov x0, #1
	a.want("x0 on the first CPU", call(a), 1)
	b.want("x0 on the second CPU", call(b), 1)
	f := a.jitPage().pg.block(0)
	if f == nil || b.jitPage().pg.block(0) != f || b.e.Stats.Blocks != 0 {
		t.Fatalf("the second CPU made %d blocks", b.e.Stats.Blocks)
	}
	page := a.ram[a.phys(jitVA):][:1<<12]

	// A third CPU stores into f, and says so afterwards.
	a.code(jitVA, 0xd2800120) // mov x0, #9
	if b.e.Changed(page) {
		t.Error("the second CPU keeps code that changed")
	}
	b.want("x0 on the second CPU after the store", call(b), 9)
	if !f.dropped {
		t.Error("the block of the code that changed is still there")
	}
	blocks := a.e.Stats.Blocks
	if a.e.Changed(page) {
		t.Error("the first CPU keeps a block that the second one dropped")
	}
	a.want("x0 on the first CPU after the store", call(a), 9)
	if a.e.Stats.Blocks != blocks || a.jitPage().pg.block(0) != b.jitPage().pg.block(0) {
		t.Error("the first CPU made the new block again")
	}
}

// While another CPU's translated code stores into a page unheard, no branch
// goes straight from one block of the page to another: the CPUs that run
// the page's code as they found it would take it too.
func TestSharedCodeOpened(t *testing.T) {
	ms := sharedMachines(t, 2)
	a, b := ms[0], ms[1]
	open := false
	for _, m := range ms {
		m.e.Linkable(func([]byte) bool { return open })
	}
	a.run(counting...)
	pg := a.e.pages[a.phys(codeVA)>>12]
	if pg == nil || len(pg.links) == 0 {
		t.Fatal("no branch goes straight to a block of the page")
	}
	open = true
	b.e.Opened(a.ram[a.phys(codeVA):][:1<<12])
	if len(pg.links) != 0 {
		t.Fatalf("%d branches still go straight to a block of the page", len(pg.links))
	}
	for _, m := range ms {
		m.run(counting...)
		m.want("x0 while the page is open", m.reg(0), 1000)
	}
	if len(pg.links) != 0 {
		t.Errorf("%d branches were linked while the page is open", len(pg.links))
	}
	open = false
	b.run(counting...)
	if len(pg.links) == 0 {
		t.Error("no branch was linked again once the page was closed")
	}
}

// An engine of code that several run takes the blocks of a page for its
// jump cache under the code's lock, and puts them there after it let go
// (led): not if it took the page out of the jump cache in between.
func TestSharedCodeLead(t *testing.T) {
	ms := sharedMachines(t, 2)
	a, b := ms[0], ms[1]
	a.run(counting...)
	b.run(counting...)
	e, vpn := b.e, uint64(codeVA>>12)
	v := e.views[b.phys(codeVA)>>12]
	listed := func() (n int) {
		for _, blk := range v.pg.far {
			pc := codeVA | uint64(blk.off)
			if j := &e.st.jc[jcIndex(pc)]; j.pc == pc && j.host != 0 || j.pc2 == pc && j.host2 != 0 {
				n++
			}
		}
		return n
	}
	if len(v.pg.far) == 0 || len(v.pg.far) == len(v.pg.blocks) {
		t.Fatalf("far code leads to %d of the page's %d blocks", len(v.pg.far), len(v.pg.blocks))
	}
	e.unseen(v)
	v.note(vpn)
	e.lead(v, codeVA)
	if n := listed(); n != 0 {
		t.Fatalf("lead put %d blocks in the jump cache", n)
	}
	e.led()
	if n := listed(); n != len(v.pg.far) {
		t.Fatalf("led put %d of %d blocks in the jump cache", n, len(v.pg.far))
	}
	e.unseen(v)
	v.note(vpn)
	e.lead(v, codeVA)
	e.unseen(v)
	e.led()
	if n := listed(); n != 0 {
		t.Errorf("led put %d blocks of a page that went out of the jump cache", n)
	}
}

// Code that fills up starts again once no CPU runs it, and each engine
// forgets what it knew of it before it runs again.
func TestSharedCodeReset(t *testing.T) {
	ms := sharedMachines(t, 2)
	for _, m := range ms {
		m.run(counting...)
	}
	code := ms[0].e.Code
	// Room for less than the code spares, at a place aligned for any
	// host's instructions.
	if segmented {
		code.next = len(code.code) - code.spare() + 16
	} else {
		code.pos = len(code.code) - code.spare() + 16
	}
	ms[0].code(codeVA, 0xd2800540, svc) // mov x0, #42
	ms[0].e.Flush(codeVA, codeVA+0x1000)
	ms[0].start(codeVA)
	ms[0].want("x0 of other code", ms[0].reg(0), 42)
	if !code.Full() {
		t.Fatal("code with less room than it spares is not full")
	}
	code.Reset()
	if code.Full() || code.pos != code.stubs {
		t.Fatal("the code did not start again")
	}
	before := ms[1].e.Stats.Blocks
	for i, m := range ms {
		m.run(counting...)
		m.want("x0 after the code started again", m.reg(0), 1000)
		if m.e.Stats.Resets != 1 {
			t.Errorf("CPU %d counted %d resets", i, m.e.Stats.Resets)
		}
	}
	if ms[1].e.Stats.Blocks != before {
		t.Error("the second CPU made blocks that the first one made again")
	}
}

// Several CPUs run code that one of them changes, each on a goroutine of its
// own: they make blocks, find them, branch straight to them and drop them
// at once. Each hears of the change before it runs again, as it would be
// asked to, and runs what the code is then. With -race, this checks that
// what they share they share under the code's lock.
func TestSharedCodeConcurrent(t *testing.T) {
	const cpus = 4
	ms := sharedMachines(t, cpus)
	ms[0].mapPage(jitVA, pteR|pteW|pteX|pteD)
	ms[0].code(codeVA,
		movX9Jit,
		0xd2801901, // mov x1, #200
		0xd63f0120, // loop: blr x9
		0xf1000421, // subs x1, x1, #1
		0x54ffffc1, // b.ne loop
		svc)
	jit := ms[0].phys(jitVA)
	page := ms[0].ram[jit:][:1<<12]
	set := func(value uint32) {
		binary.LittleEndian.PutUint32(page, 0xd2800000|value<<5) // mov x0, #value
		binary.LittleEndian.PutUint32(page[4:], ret)
	}
	set(0)
	var (
		code    sync.RWMutex // held to write the code, and to run it
		version atomic.Uint32
		ran     atomic.Int64 // rounds that the CPUs ran
		left    atomic.Int32 // CPUs that still run
		wg      sync.WaitGroup
	)
	left.Store(cpus)
	rounds := 200
	if testing.Short() {
		rounds = 50
	}
	for k, m := range ms {
		cpu, regs := uint64(0x3000+0x1000*k), uint64(0x3800+0x1000*k)
		binary.LittleEndian.PutUint64(m.ram[cpu+cpuPGD:], testPGD)
		m.e.PGD = testPGD
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer left.Add(-1)
			heard := uint32(0)
			for range rounds {
				code.RLock()
				v := version.Load()
				if v != heard {
					m.e.Changed(page)
					heard = v
				}
				binary.LittleEndian.PutUint64(m.ram[cpu+CPUBudget:], 1<<20)
				binary.LittleEndian.PutUint64(m.ram[regs+RegPC:], codeVA)
				_, event := m.e.Run(cpu, regs, true)
				got := binary.LittleEndian.Uint64(m.ram[regs:])
				code.RUnlock()
				ran.Add(1)
				if event != EvSyscall || got != uint64(v) {
					t.Errorf("CPU %d: event %d, x0 = %d after version %d", k, event, got, v)
					return
				}
			}
		}()
	}
	// A new version once each CPU may have run the last one.
	for v := uint32(1); v <= uint32(rounds/4); v++ {
		for ran.Load() < int64(v-1)*cpus && left.Load() == cpus {
			runtime.Gosched()
		}
		code.Lock()
		set(v)
		version.Store(v)
		code.Unlock()
	}
	wg.Wait()
	var blocks uint64
	for _, m := range ms {
		blocks += m.e.Stats.Blocks
	}
	t.Logf("%d blocks made by %d CPUs", blocks, cpus)
}

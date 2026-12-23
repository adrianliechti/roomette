//go:build (linux && (amd64 || arm64)) || (darwin && arm64)

package vmm

import (
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/accel"
	"golang.org/x/sys/unix"
)

// The host copies codeSize bytes from the start of the monitor.
func TestMonitorSize(t *testing.T) {
	start := uintptr(monitorCode())
	if name := runtime.FuncForPC(start + codeSize).Name(); !strings.HasSuffix(name, ".monitor") {
		t.Errorf("the monitor is shorter than %d bytes: %s follows", codeSize, name)
	}
	if name := runtime.FuncForPC(start + codeSize + 2048).Name(); strings.HasSuffix(name, ".monitor") {
		t.Errorf("the monitor is longer than %d bytes", codeSize)
	}
}

// A guest is a VM and page tables in the format of Roomette's Linux.
type guest struct {
	handled int // page faults before the last exit that want saw
	t       testing.TB
	ram     []byte
	next    uint64 // free physical page
	boot    time.Time
	vm      accel.VM
	cpu     accel.VCPU
	entry   accel.Entry
}

const (
	physicalBase = 0x20000 // of Linux in its linear memory
	frameOffset  = 0x1000
	codeAddress  = 0x400000
	dataAddress  = 0x7f1234567000

	readOnly  = linuxValid | linuxRead | linuxUser | linuxAccessed
	readWrite = readOnly | linuxWrite | linuxDirty
	readExec  = readOnly | linuxExec
)

func newGuest(t testing.TB) *guest {
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
	ram, err := unix.Mmap(-1, 0, 32<<20, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Munmap(ram) })
	g := &guest{t: t, ram: ram, next: pageSize, boot: time.Now()}
	g.vm, err = Open(t.Context(), accel.Config{
		Arch: runtime.GOARCH, CPUs: 1, ABIVersion: accel.ABIVersion, Features: ^uint64(0),
		Memory: ram, ClockNS: g.now,
	})
	if errors.Is(err, accel.ErrUnavailable) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if g.cpu, err = g.vm.NewVCPU(0); err != nil {
		t.Fatal(errors.Join(err, g.vm.Close()))
	}
	t.Cleanup(func() {
		if err := errors.Join(g.cpu.Close(), g.vm.Close()); err != nil {
			t.Error(err)
		}
	})
	g.entry = accel.Entry{RegistersOffset: frameOffset, Features: g.vm.SupportedFeatures(), Budget: 200000}
	g.entry.Space = g.space()
	return g
}

func (g *guest) now() uint64 { return uint64(time.Since(g.boot)) }

func (g *guest) page() uint64 {
	g.next += pageSize
	return g.next - pageSize
}

// space returns empty page tables.
func (g *guest) space() accel.AddressSpace {
	return accel.AddressSpace{PhysicalBase: physicalBase, PageTableRoot: g.page()}
}

func (g *guest) physical(address uint64) []byte { return g.ram[physicalBase+address:][:pageSize] }

// protect maps a page of the address space that runs, or changes it.
func (g *guest) protect(address, physical, flags uint64) {
	at := g.entry.Space.PageTableRoot
	for shift := 39; ; shift -= 9 {
		entry := g.physical(at)[address>>shift&511*8:]
		if shift == 12 {
			binary.LittleEndian.PutUint64(entry, physical>>12<<10|flags)
			return
		}
		value := binary.LittleEndian.Uint64(entry)
		if value == 0 {
			value = g.page()>>12<<10 | linuxValid
			binary.LittleEndian.PutUint64(entry, value)
		}
		at = value >> 10 << 12
	}
}

func (g *guest) flush(address uint64) {
	if err := g.cpu.Flush(accel.Invalidation{Space: g.entry.Space, Start: address, End: address + pageSize}); err != nil {
		g.t.Fatal(err)
	}
}

// load maps new pages with code at codeAddress and runs from there.
func (g *guest) load(code []byte) {
	for at := uint64(0); at < uint64(len(code)); at += pageSize {
		page := g.page()
		copy(g.physical(page), code[at:])
		g.protect(codeAddress+at, page, readExec)
		g.flush(codeAddress + at)
	}
	g.setPC(codeAddress)
}

func (g *guest) frame() []byte { return g.ram[frameOffset:][:frameSize] }

func (g *guest) run() accel.Exit {
	g.t.Helper()
	exit, err := g.cpu.Run(g.entry)
	if err != nil {
		g.t.Fatal(err)
	}
	return exit
}

// want runs the guest until it leaves for reason, over the ends of slices.
func (g *guest) want(want accel.Exit) {
	g.t.Helper()
	exit := g.run()
	for i := 0; exit.Reason == accel.TimeSliceExpired && want.Reason != exit.Reason && i < 100; i++ {
		exit = g.run()
	}
	g.handled = exit.Handled
	if exit.Handled = 0; exit != want {
		g.t.Fatalf("exit %+v at %#x, want %+v", exit, g.pc(), want)
	}
}

var syscallExit = accel.Exit{Reason: accel.Syscall}

// Every register that user code has survives, and nothing else changes.
func TestRegisters(t *testing.T) {
	g := newGuest(t)
	random := rand.New(rand.NewPCG(1, 2))
	for range 50 {
		g.load(syscallCode)
		g.randomFrame(random)
		before := append([]byte(nil), g.frame()...)
		g.want(syscallExit)
		g.expectSyscall(before)
		for i, want := range before {
			if got := g.frame()[i]; got != want {
				t.Fatalf("byte %d of the registers is %#x, want %#x", i, got, want)
			}
		}
	}
}

// User code changes each register, and the frame has the changes.
func TestChangedRegisters(t *testing.T) {
	g := newGuest(t)
	g.load(changeCode)
	g.want(syscallExit)
	g.expectChanged()
}

func TestFaults(t *testing.T) {
	g := newGuest(t)
	g.load(accessCode)
	fault := func(address uint64, access accel.Access) accel.Exit {
		return accel.Exit{Reason: accel.PageFault, Address: address, Access: access}
	}
	at := func(store bool, address, value uint64) {
		pc := uint64(codeAddress)
		if store {
			pc += storeOffset
		}
		g.setPC(pc)
		g.setArguments(address, value)
	}
	word := func(page uint64) []byte { return g.physical(page)[8:] }
	const address = dataAddress + 8

	at(false, address, 0)
	g.want(fault(address, accel.Read))
	first, second := g.page(), g.page()
	binary.LittleEndian.PutUint64(word(first), 111)
	binary.LittleEndian.PutUint64(word(second), 222)

	// The page is there now, and the load goes on where it was.
	g.protect(dataAddress, first, readOnly)
	g.want(syscallExit)
	if got := g.result(); got != 111 {
		t.Fatalf("read %d", got)
	}
	// Linux wants to see the first store to a page.
	at(true, address, 333)
	g.want(fault(address, accel.Write))
	g.protect(dataAddress, first, readOnly|linuxWrite)
	g.want(fault(address, accel.Write))
	g.protect(dataAddress, first, readWrite)
	g.want(syscallExit)
	if got := binary.LittleEndian.Uint64(word(first)); got != 333 {
		t.Fatalf("stored %d", got)
	}
	// Another page takes its place.
	g.protect(dataAddress, second, readOnly)
	g.flush(dataAddress)
	at(false, address, 0)
	g.want(syscallExit)
	if got := g.result(); got != 222 {
		t.Fatalf("read %d of the page that was replaced", got)
	}
	at(true, address, 444)
	g.want(fault(address, accel.Write))
	g.protect(dataAddress, 0, 0)
	g.flush(dataAddress)
	at(false, address, 0)
	g.want(fault(address, accel.Read))

	// Data is not code, and Linux's half of the addresses is nobody's.
	g.protect(dataAddress, second, readWrite)
	g.flush(dataAddress)
	g.setPC(dataAddress)
	g.want(fault(dataAddress, accel.Execute))
	at(false, monitorVA+statePage*pageSize, 0)
	g.want(fault(monitorVA+statePage*pageSize, accel.Read))
	at(true, monitorVA+codePage*pageSize, 0)
	g.want(fault(monitorVA+codePage*pageSize, accel.Write))
	// Neither is a page without Linux's user bit.
	g.protect(dataAddress, second, readWrite&^linuxUser)
	g.flush(dataAddress)
	at(false, address, 0)
	g.want(fault(address, accel.Read))
}

// Code that Linux replaced runs, once it flushed the page.
func TestNewCode(t *testing.T) {
	g := newGuest(t)
	page := g.page()
	for i := range uint64(20) {
		copy(g.physical(page), returnCode(i))
		g.protect(codeAddress, page, readExec)
		g.flush(codeAddress)
		g.setPC(codeAddress)
		g.want(syscallExit)
		if got := g.result(); got != i {
			t.Fatalf("version %d of the code ran, not %d", got, i)
		}
	}
}

// More address spaces than the VM caches take turns.
// An exit says how many page faults came before it that Linux did not see.
func TestHandled(t *testing.T) {
	g := newGuest(t)
	g.load(accessCode)
	const address = 0x10_0000
	g.protect(address, g.page(), readWrite)
	for i, want := range []int{2, 0} { // the code and the data, then neither
		g.setPC(codeAddress)
		g.setArguments(address, 0)
		g.want(syscallExit)
		if g.handled != want {
			t.Errorf("run %d: %d page faults handled, want %d", i, g.handled, want)
		}
	}
}

func TestSpaces(t *testing.T) {
	g := newGuest(t)
	const count = maxSpaces + 4
	var spaces [count]accel.AddressSpace
	var pages [count]uint64
	// The first and the last page of user code, where stacks are.
	addresses := [2]uint64{pageSize, userLimit - pageSize}
	for i := range spaces {
		spaces[i] = g.space()
		g.entry.Space = spaces[i]
		g.load(accessCode)
		pages[i] = g.page()
		g.protect(addresses[i&1], pages[i], readWrite)
	}
	for round := range uint64(4) {
		for i := range spaces {
			g.entry.Space = spaces[i]
			value := uint64(i)<<8 | round
			binary.LittleEndian.PutUint64(g.physical(pages[i]), value)
			g.setPC(codeAddress)
			g.setArguments(addresses[i&1], 0)
			g.want(syscallExit)
			if got := g.result(); got != value {
				t.Fatalf("space %d reads %#x, want %#x", i, got, value)
			}
		}
		// Give some of them another page while they do not run.
		for i := 0; i < count; i += 3 {
			g.entry.Space = spaces[i]
			pages[i] = g.page()
			g.protect(addresses[i&1], pages[i], readWrite)
			if round&1 == 0 {
				g.flush(addresses[i&1])
			}
		}
		if round&1 != 0 {
			if err := g.cpu.Flush(accel.Invalidation{AllSpaces: true}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// The guest's counter is the host's clock, which it never passes.
func TestClock(t *testing.T) {
	g := newGuest(t)
	g.load(clockCode)
	var last uint64
	lag := time.Hour
	for range 2000 {
		before := g.now()
		g.setPC(codeAddress)
		if exit := g.run(); exit.Reason == accel.InterpretOne {
			t.Skip("the host does not know the frequency of its counter")
		} else if exit.Reason != accel.Syscall {
			continue
		}
		got, after := g.counter(), g.now()
		if got < before || got > after || got < last {
			t.Fatalf("the clock is at %d between %d and %d, after %d", got, before, after, last)
		}
		last, lag = got, min(lag, time.Duration(after-got))
	}
	t.Logf("at best %v from the counter to Linux", lag)
}

func TestInterrupt(t *testing.T) {
	g := newGuest(t)
	g.load(loopCode)
	count := g.result()
	for range 20 {
		start := time.Now()
		g.want(accel.Exit{Reason: accel.TimeSliceExpired})
		if d := time.Since(start); d > time.Second {
			t.Fatalf("a slice took %v", d)
		}
	}
	if g.result() == count {
		t.Fatal("the loop did not run")
	}
	// From another goroutine, without waiting for the watcher.
	c := g.cpu.(*vcpu)
	c.watcher.close()
	go func() {
		for c.runs.Load()&1 == 0 {
			time.Sleep(time.Millisecond)
		}
		g.cpu.Interrupt()
	}()
	g.want(accel.Exit{Reason: accel.TimeSliceExpired})
	g.cpu.Interrupt() // of nothing
	g.load(syscallCode)
	g.want(syscallExit)
}

// The interpreter takes what the monitor does not know.
func TestOtherTraps(t *testing.T) {
	g := newGuest(t)
	for name, code := range otherCode {
		g.load(code)
		g.setArguments(0, 0)
		g.want(accel.Exit{Reason: accel.InterpretOne})
		if g.pc() != codeAddress {
			t.Fatalf("%s left at %#x", name, g.pc())
		}
	}
}

func BenchmarkSyscall(b *testing.B) {
	g := newGuest(b)
	g.load(syscallCode)
	for b.Loop() {
		g.setPC(codeAddress)
		if _, err := g.cpu.Run(g.entry); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkClock(b *testing.B) {
	g := newGuest(b)
	g.load(clockCode)
	for b.Loop() {
		g.setPC(codeAddress)
		if _, err := g.cpu.Run(g.entry); err != nil {
			b.Fatal(err)
		}
	}
}

//go:build arm64 || amd64

package roomette

import (
	"encoding/binary"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/internal/a64"
	"github.com/adrianliechti/roomette/internal/x64"
)

func TestSwitcher(t *testing.T) {
	var s switcher
	space := accel.AddressSpace{PageTableRoot: 4096}
	p := s.program(space)
	exit := accel.Exit{Reason: accel.Syscall}
	direct := func(runs int, took time.Duration) {
		for range runs {
			s.exited(exit, took)
			s.countDirect(p)
		}
	}
	translated := func(runs int, instructions uint64) {
		for range runs {
			s.countTranslated(p, instructions)
		}
	}
	want := func(what string, want bool, changes int) {
		t.Helper()
		if p.direct != want || s.toDirect+s.toTranslated != changes {
			t.Fatalf("%s: direct %t after %d changes", what, p.direct, s.toDirect+s.toTranslated)
		}
	}
	want("a new program", false, 0)
	translated(10*switchRuns, 300)
	want("system calls", false, 0)
	translated(switchInstructions/200_000+1, 200_000)
	want("computing, before a window of runs", true, 1)
	s.exitCost = time.Microsecond
	direct(10*switchRuns, 10*time.Microsecond)
	want("computing", true, 1)
	// Between the thresholds a program stays where it is.
	direct(10*switchRuns, 1800*time.Nanosecond)
	want("some of both, direct", true, 1)
	direct(switchRuns, 1100*time.Nanosecond)
	want("system calls again", false, 2)
	translated(10*switchRuns, 3000)
	want("some of both, translated", false, 2)

	// Page faults cost more than system calls: that is not computing.
	translated(switchInstructions/200_000+1, 200_000)
	want("computing again", true, 3)
	exit.Reason = accel.PageFault
	direct(switchRuns, 4*time.Microsecond)
	want("page faults", false, 4)
	// Nor are those that the backend handled.
	translated(switchInstructions/200_000+1, 200_000)
	want("computing once more", true, 5)
	exit.Handled = 4
	direct(switchRuns, 21*time.Microsecond)
	want("handled page faults", false, 6)

	// An exit that costs more takes more computing to pay.
	s.exitCost = 10 * time.Microsecond
	translated(switchRuns, 20_000)
	want("computing, with slow exits", false, 6)
	s.exitCost = time.Millisecond
	translated(2*(switchInstructions/200_000+1), 200_000) // a window may have begun
	want("nothing but computing, with slow exits", true, 7)

	if s.program(accel.AddressSpace{PageTableRoot: 8192}) == p || s.program(space) != p {
		t.Error("address spaces share a program")
	}
	for i := range uint64(3 * maxPrograms) {
		s.program(accel.AddressSpace{PageTableRoot: i << 12})
	}
	if len(s.programs) > maxPrograms {
		t.Errorf("%d programs", len(s.programs))
	}
}

// A flushingVCPU has every direct run end with a system call.
type flushingVCPU struct {
	testVCPU
	flushed []accel.Invalidation
}

func (c *flushingVCPU) Flush(change accel.Invalidation) error {
	c.flushed = append(c.flushed, change)
	return nil
}

// The backend maps code again, and so cleans the caches, after a program
// comes from the translator or translated code said that there is new code.
// The translators look at their code again after a direct run.
func TestSwitchCoherence(t *testing.T) {
	user, _ := directFixture(t)
	d, vcpu, rechecks := user.direct, &flushingVCPU{}, 0
	vcpu.run = func(accel.Entry) (accel.Exit, error) { return accel.Exit{Reason: accel.Syscall}, nil }
	d.vcpu, d.on, d.recheck = vcpu, true, func() { rechecks++ }
	if hostIsAMD64 {
		user.amd64.EnableNative()
		user.amd64.SetISA(x64.SupportedISA)
	} else {
		jit, err := a64.New(user.ram, 1<<20)
		if err != nil {
			t.Skip(err)
		}
		t.Cleanup(jit.Close)
		user.arm64JIT = jit
		user.arm64.SetISA(a64.SupportedISA)
	}
	if !user.translatesHostISA() {
		t.Skip("this host does not translate")
	}
	step := func(instructions uint64) {
		t.Helper()
		if _, err := user.runHostISA(0, 4096, func(cpu, regs uint64) uint64 {
			count := user.ram[a64.CPUICount:]
			binary.LittleEndian.PutUint64(count, binary.LittleEndian.Uint64(count)+instructions)
			return a64.EvBudget
		}); err != nil {
			t.Fatal(err)
		}
	}
	p := d.program(user.addressSpace(0))
	step(switchInstructions)
	if !p.direct || len(vcpu.flushed) != 1 || vcpu.flushed[0].AllSpaces || vcpu.flushed[0].Space != user.addressSpace(0) {
		t.Fatalf("direct %t, flushes %+v", p.direct, vcpu.flushed)
	}
	step(0)
	d.newCode = true
	step(0)
	step(0)
	if vcpu.runs != 3 || len(vcpu.flushed) != 2 || !vcpu.flushed[1].AllSpaces {
		t.Fatalf("%d direct runs, flushes %+v", vcpu.runs, vcpu.flushed)
	}
	p.direct = false
	step(1)
	step(1)
	if vcpu.runs != 3 || rechecks != 1 {
		t.Fatalf("%d direct runs, %d rechecks", vcpu.runs, rechecks)
	}
}

// The kernel's links to translated code come after a while without direct
// runs, and are gone before the next one and after a time.
func TestSwitchLinks(t *testing.T) {
	user, _ := directFixture(t)
	d, vcpu := user.direct, &flushingVCPU{}
	d.vcpu, d.on = vcpu, true
	var links atomic.Bool
	d.setLinks = func(on bool) { links.Store(on) }
	vcpu.run = func(accel.Entry) (accel.Exit, error) {
		if links.Load() {
			t.Error("a direct run with links")
		}
		return accel.Exit{Reason: accel.Syscall}, nil
	}
	if hostIsAMD64 {
		user.amd64.EnableNative()
		user.amd64.SetISA(x64.SupportedISA)
	} else {
		jit, err := a64.New(user.ram, 1<<20)
		if err != nil {
			t.Skip(err)
		}
		t.Cleanup(jit.Close)
		user.arm64JIT = jit
		user.arm64.SetISA(a64.SupportedISA)
	}
	if !user.translatesHostISA() {
		t.Skip("this host does not translate")
	}
	step := func(runs int) {
		t.Helper()
		for range runs {
			if _, err := user.runHostISA(0, 4096, func(cpu, regs uint64) uint64 { return a64.EvSyscall }); err != nil {
				t.Fatal(err)
			}
		}
	}
	step(linkAfter - 1)
	if links.Load() {
		t.Fatal("links too early")
	}
	step(1)
	if !links.Load() {
		t.Fatal("no links")
	}
	p := d.program(user.addressSpace(0))
	before := *p
	step(1)
	if links.Load() && *p != before {
		t.Fatal("a run beside the links counts")
	}
	p.direct = true
	step(1)
	if links.Load() || vcpu.runs != 1 {
		t.Fatalf("links %t after %d direct runs", links.Load(), vcpu.runs)
	}
	p.direct = false
	step(linkAfter)
	if !links.Load() {
		t.Fatal("no links again")
	}
	for deadline := time.Now().Add(5 * time.Second); links.Load(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the links stay")
		}
	}
}

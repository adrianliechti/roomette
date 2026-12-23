//go:build arm64 || amd64

package roomette

import (
	"encoding/binary"
	"os"
	"sync/atomic"
	"time"

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/internal/a64"
)

// A program of the host's architecture runs directly or translated, whichever
// is faster for what it does. Directly its code is several times as fast,
// but each system call and page fault has to leave the virtual machine,
// which costs what thousands of instructions do. The translators call Linux
// as a function.
//
// So a program that is in Linux every microsecond or so is translated, and
// one that computes runs directly. A program is an address space here. It
// starts translated: most programs that end soon mostly load and call. The
// choice is made again after each window of runs, and the thresholds are
// apart, so that a program between them stays as it is.
//
// With code that takes k times as long translated, and an exit that costs e,
// running directly pays if the code between two exits takes longer than
// e/(k-1). k is 2 to 3 for most code. For a direct program a clock says how
// long that is. A translated one has its instructions counted, which costs
// less and leaves out the time in which its code is translated.
type switcher struct {
	on bool
	// What the shortest direct run to a system call and to a page fault
	// took, or 0, and what the backend's runs of this entry took and cost.
	exitCost, faultCost time.Duration
	took, cost          time.Duration
	newCode             bool // translated code said that there is new code (IC IVAU)

	// While no program runs directly, the compiled kernel calls translated
	// code without Go (setLinks, linkTranslators). Direct stores go past the
	// translators, so the links go before a direct run. They also go after
	// a while, for Go to see which programs compute.
	setLinks func(on bool) // or nil
	linked   atomic.Bool   // the timer that ends the links clears it, too
	quiet    int           // translated runs since the last direct one, or since the links

	programs map[accel.AddressSpace]*program
	space    accel.AddressSpace // of last
	last     *program

	toDirect, toTranslated int // changes, for the tests
}

type program struct {
	direct       bool
	runs         int
	busy, cost   time.Duration // of these runs, if direct, and of that for the exits
	instructions uint64        // of these runs, if translated
}

const (
	// A window ends after so many runs. That of a translated program also
	// ends after so many instructions: one that computes does not wait.
	switchRuns         = 256
	switchInstructions = 500_000
	// A translated program with more instructions than this in a run, for
	// each microsecond of an exit, is one that computes.
	computes = 5000
	// So does one with this many, however slow exits are: a host that is
	// slow at them may be slow at everything, and a slice has an end.
	surelyComputes = 50_000
	// What an exit costs until a direct program showed it.
	usualExit = time.Microsecond

	maxPrograms = 1024

	// How long the links stay. Counting a window after each takes a few
	// percent of that. A program that begins to compute waits this long to
	// run directly.
	linkTime = 10 * time.Millisecond
)

// switching says whether the user allows it: ROOMETTE_SWITCH=0 has every
// program of the host's architecture run directly.
func switching() bool { return os.Getenv("ROOMETTE_SWITCH") != "0" }

func (s *switcher) program(space accel.AddressSpace) *program {
	if s.last != nil && s.space == space {
		return s.last
	}
	p := s.programs[space]
	if p == nil {
		if s.programs == nil || len(s.programs) >= maxPrograms {
			// Those that still run are found out again.
			s.programs = map[accel.AddressSpace]*program{}
		}
		p = &program{}
		s.programs[space] = p
	}
	s.space, s.last = space, p
	return p
}

// exited adds a run of the backend that took so long to those of this entry.
// The shortest run to a system call has next to no code of the program's:
// that is what the exit costs. One to a page fault costs more, as the
// backend also maps the page then. Each kind is learned by itself, or a
// program that only touches memory would look like one that computes.
func (s *switcher) exited(reason accel.ExitReason, took time.Duration) {
	cost := s.exit()
	switch reason {
	case accel.Syscall:
		cost = shortest(&s.exitCost, took)
	case accel.PageFault:
		cost = shortest(&s.faultCost, took)
	}
	s.took += took
	s.cost += cost
}

func shortest(known *time.Duration, took time.Duration) time.Duration {
	if *known == 0 || took < *known {
		*known = max(took, 1)
	}
	return *known
}

func (s *switcher) exit() time.Duration {
	if s.exitCost == 0 {
		return usualExit
	}
	return s.exitCost
}

// switchEvery is for the tests: if it is not zero, every program changes
// sides after so many runs.
var switchEvery int

// linkAfter is how many translated runs in a row it takes for the links.
// The tests change it.
var linkAfter = switchRuns

// ranTranslated counts a run of a translator for either architecture.
func (s *switcher) ranTranslated() {
	if s.setLinks == nil || !s.on || s.linked.Load() {
		return
	}
	if s.quiet++; s.quiet < linkAfter {
		return
	}
	s.quiet = 0
	s.linked.Store(true)
	s.setLinks(true)
	time.AfterFunc(linkTime, s.unlink)
}

// unlink has every entry to user code come to Go again. The kernel's code
// runs on the caller's thread, or sees the change at its next entry.
func (s *switcher) unlink() {
	if s.setLinks != nil && s.linked.Load() {
		s.setLinks(false)
		s.linked.Store(false)
	}
}

// countDirect counts a run of a direct program, which may change sides.
func (s *switcher) countDirect(p *program) {
	p.runs++
	p.busy += s.took
	p.cost += s.cost
	s.took, s.cost = 0, 0
	if switchEvery != 0 {
		p.direct = p.runs%switchEvery != 0
		return
	}
	if p.runs < switchRuns {
		return
	}
	if p.busy < p.cost*3/2 {
		p.direct = false
		s.toTranslated++
	}
	p.runs, p.busy, p.cost = 0, 0, 0
}

// countTranslated counts a run of a translated program, and reports whether
// the program runs directly from now on.
func (s *switcher) countTranslated(p *program, instructions uint64) bool {
	p.runs++
	p.instructions += instructions
	if switchEvery != 0 {
		p.direct = p.runs%switchEvery == 0
		return p.direct
	}
	if p.runs < switchRuns && p.instructions < switchInstructions {
		return false
	}
	mean := p.instructions / uint64(p.runs)
	p.runs, p.instructions = 0, 0
	if mean <= min(surelyComputes, computes*uint64(s.exit())/uint64(time.Microsecond)) {
		return false
	}
	p.direct = true
	s.toDirect++
	return true
}

// runHostISA runs a program of the host's architecture on the side that it
// is on.
func (n *userCPU) runHostISA(cpu, regs uint64, translate func(cpu, regs uint64) uint64) (uint64, error) {
	d := n.direct
	if !d.on || !n.translatesHostISA() {
		return n.runDirect(cpu, regs)
	}
	space := n.addressSpace(cpu)
	p := d.program(space)
	// An exit of translated code that the kernel's code ran is the
	// translator's to finish, whatever side the program is on.
	if p.direct && !n.pendingExit() {
		d.unlink()
		d.quiet = 0
		if d.newCode {
			// Translated programs clean no caches of the host. The backend
			// does when it maps a page.
			d.newCode = false
			if err := d.vcpu.Flush(accel.Invalidation{AllSpaces: true}); err != nil {
				return 0, err
			}
		}
		event, err := n.runDirect(cpu, regs)
		d.countDirect(p)
		return event, err
	}
	d.handOver()
	retired := n.ram[cpu+a64.CPUICount:][:8]
	before := binary.LittleEndian.Uint64(retired)
	// With the links Go only sees the runs that need it, which are longer
	// than the others: they say nothing of the program.
	all := !d.linked.Load()
	event := translate(cpu, regs)
	d.ranTranslated()
	if p.direct || !all {
		return event, nil
	}
	if d.countTranslated(p, binary.LittleEndian.Uint64(retired)-before) {
		// The program may have been in the middle of making code.
		return event, d.vcpu.Flush(accel.Invalidation{Space: space, End: ^uint64(0)})
	}
	return event, nil
}

// pendingExit says whether a translator has to run next (Engine.Native).
func (n *userCPU) pendingExit() bool {
	return n.arm64JIT != nil && n.arm64JIT.Pending() || n.amd64.Pending()
}

// translatesHostISA says whether there is another side to change to: not
// where the interpreter would run what does not run directly.
func (n *userCPU) translatesHostISA() bool {
	if hostIsAMD64 {
		return n.amd64.Translates()
	}
	return n.arm64JIT != nil && a64.Translates(n.arm64.ISA())
}

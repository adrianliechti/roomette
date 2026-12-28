//go:build arm64 || amd64

package roomette

import (
	"encoding/binary"
	"math/bits"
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

// The compiled kernel runs a direct program without Go too, if the backend has
// code for that: only the one that ran last, until its window ends, and only
// up to a system call. Go gets all else, and what these runs took.
type directLink struct {
	code   uintptr
	link   *accel.Link // or nil
	armed  uint64      // what link.Left was
	setRun func()      // has the kernel call the code, or nil
	runs   atomic.Bool // it does, until the links to translated code change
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
// program that only touches memory would look like one that computes. So
// would one after a fork, whose pages the backend maps again one by one,
// without the faults that it handled.
func (s *switcher) exited(exit accel.Exit, took time.Duration) {
	cost := s.exit()
	switch exit.Reason {
	case accel.Syscall:
		cost = shortest(&s.exitCost, took)
	case accel.PageFault:
		cost = shortest(&s.faultCost, took)
	}
	s.took += took
	s.cost += cost + time.Duration(exit.Handled)*max(s.exit(), s.faultCost)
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
	s.endWindow(p)
}

// endWindow chooses the side of a direct program after a window of runs.
func (s *switcher) endWindow(p *program) {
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

func (l *directLink) ticks(n uint64) time.Duration {
	high, low := bits.Mul64(n, l.link.Scale)
	return time.Duration(high<<32 | low>>32)
}

// arm lets the compiled kernel run the direct program that just ran.
func (d *directCPU) arm(space accel.AddressSpace, runs int, features uint64) {
	if d.link == nil || d.setRun == nil || switchEvery != 0 || runs >= switchRuns || features != d.supportedFeatures {
		return
	}
	d.armed = uint64(switchRuns - runs)
	d.link.Space, d.link.Left = space, d.armed
	d.link.Took, d.link.Shortest = 0, ^uint64(0)
	if !d.runs.Load() {
		d.setRun()
	}
}

// disarm ends that, and counts the runs that there were. An exit that Go did
// not take goes: the program comes to it again.
func (d *directCPU) disarm() {
	d.collect()
	if d.link != nil {
		d.link.Exited = 0
	}
}

func (d *directCPU) collect() {
	if d.armed == 0 {
		return
	}
	l := d.link
	runs := d.armed - l.Left
	d.armed, l.Left = 0, 0
	if runs == 0 || !d.on {
		return
	}
	p := d.program(l.Space)
	p.runs += int(runs)
	p.busy += d.ticks(l.Took)
	p.cost += time.Duration(runs) * shortest(&d.exitCost, d.ticks(l.Shortest))
	d.endWindow(p)
}

// runHostISA runs a program of the host's architecture on the side that it
// is on.
func (n *userCPU) runHostISA(cpu, regs uint64, translate func(cpu, regs uint64) uint64) (uint64, error) {
	d := n.direct
	d.collect()
	space := n.addressSpace(cpu)
	if !d.on || !n.translatesHostISA() {
		event, err := n.runDirect(cpu, regs)
		d.arm(space, 0, n.hostFeatures())
		return event, err
	}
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
		if d.countDirect(p); p.direct {
			d.arm(space, p.runs, n.hostFeatures())
		}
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

// hostFeatures is what Linux enabled for programs of the host's architecture.
func (n *userCPU) hostFeatures() uint64 {
	if hostIsAMD64 {
		return n.amd64.ISA()
	}
	return n.arm64.ISA()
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

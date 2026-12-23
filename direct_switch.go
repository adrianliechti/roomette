//go:build arm64 || amd64

package roomette

import (
	"encoding/binary"
	"os"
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
	on       bool
	exitCost time.Duration // of the shortest direct run to a system call, or 0
	newCode  bool          // translated code said that there is new code (IC IVAU)

	programs map[accel.AddressSpace]*program
	space    accel.AddressSpace // of last
	last     *program

	toDirect, toTranslated int // changes, for the tests
}

type program struct {
	direct       bool
	runs         int
	busy         time.Duration // of these runs, if direct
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

// exited learns what an exit costs from a system call's, which has the least
// besides: the shortest has next to no code of the program's.
func (s *switcher) exited(took time.Duration) {
	if s.exitCost == 0 || took < s.exitCost {
		s.exitCost = max(took, 1)
	}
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

// countDirect counts a run of a direct program, which may change sides.
func (s *switcher) countDirect(p *program, took time.Duration) {
	p.runs++
	p.busy += took
	if switchEvery != 0 {
		p.direct = p.runs%switchEvery != 0
		return
	}
	if p.runs < switchRuns {
		return
	}
	if p.busy/time.Duration(p.runs) < s.exit()*3/2 {
		p.direct = false
		s.toTranslated++
	}
	p.runs, p.busy = 0, 0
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
	if p.direct {
		if d.newCode {
			// Translated programs clean no caches of the host. The backend
			// does when it maps a page.
			d.newCode = false
			if err := d.vcpu.Flush(accel.Invalidation{AllSpaces: true}); err != nil {
				return 0, err
			}
		}
		start := time.Now()
		event, err := n.runDirect(cpu, regs)
		d.countDirect(p, time.Since(start))
		return event, err
	}
	d.handOver()
	retired := n.ram[cpu+a64.CPUICount:][:8]
	before := binary.LittleEndian.Uint64(retired)
	event := translate(cpu, regs)
	if d.countTranslated(p, binary.LittleEndian.Uint64(retired)-before) {
		// The program may have been in the middle of making code.
		return event, d.vcpu.Flush(accel.Invalidation{Space: space, End: ^uint64(0)})
	}
	return event, nil
}

// translatesHostISA says whether there is another side to change to: not
// where the interpreter would run what does not run directly.
func (n *userCPU) translatesHostISA() bool {
	if hostIsAMD64 {
		return n.amd64.Translates()
	}
	return n.arm64JIT != nil && a64.Translates(n.arm64.ISA())
}

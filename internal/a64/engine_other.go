//go:build !amd64 && !arm64

package a64

// This host has no translator from AArch64 to its own code: an
// Interpreter's Engine is always nil, and these are the parts of one that
// the interpreter names.

// Engine is the translator, which this host does not have.
type Engine struct {
	pageTables
	ramBase uintptr
	st      *state
	isa     uint64
	foreign func(page []byte) bool
	clock   func() uint64
}

type state struct{ pre [32]uint64 }

const (
	slotExcl     = 16
	slotExclWas  = 10
	slotExclWas2 = 11
)

// Available reports whether there is a translator: not on this host.
func Available() bool { return false }

func (e *Engine) reset()                  {}
func (e *Engine) Share()                  {}
func (e *Engine) Flush(start, end uint64) {}
func (e *Engine) stored(ppn uint64)       {}
func (e *Engine) setISA(isa uint64)       {}
func (e *Engine) icache(va uint64)        {}

func (e *Engine) FlushSpace(pgd, start, end uint64) {}

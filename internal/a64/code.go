//go:build arm64 || amd64

package a64

import (
	"errors"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
)

// Code is the host code that engines translate the guest's user code to,
// and what each block of it was made from. A guest with one CPU has an
// engine with code of its own (New). One with several has one Code for the
// engines of all its CPUs (NewCode, NewWith): what one of them translates,
// the others run too, instead of translating it again. What an engine knows
// of the mappings, where it found code (its tables and jump cache) and
// whether it hears of every store into a page stays its own (view).
//
// Code that several engines use changes under its lock, by one engine at a
// time: blocks are made, a page's blocks compared with it and dropped, and
// branches patched, while the other CPUs run the code that they found
// before. A block that is dropped stays where it is until the code starts
// again, so that a CPU that is in it, or finds it before it hears, goes on
// as it would have with code of its own. Starting again takes every CPU out
// of translated code first (Full, Reset).
type Code struct {
	mu sync.Mutex
	// several says that more than one engine uses the code, and so that
	// mu is taken.
	several bool
	users   int // engines that use the code, which the last one unmaps

	code              []byte
	codeBase          uintptr
	pos, stubs        int
	entry, exitCommon uintptr

	pages  map[uint64]*page
	exits  exitTable
	resets uint64
	// isa is the guest's features that the blocks are made for: an
	// engine whose guest has others runs none of them.
	isa atomic.Uint64
	// full says that the code has little room left, and is to start
	// again once no CPU runs it (Reset).
	full atomic.Bool
}

// NewCode makes code for a guest's CPUs, with room for codeSize bytes of
// host code: several says that more than one engine is to use it.
func NewCode(codeSize int, several bool) (*Code, error) {
	if codeSize < 1<<20 || codeSize > 128<<20 {
		return nil, errors.New("a64: a code size out of range")
	}
	code, err := host.MapCode(codeSize)
	if err != nil {
		return nil, err
	}
	c := &Code{several: several, code: code, codeBase: uintptr(unsafe.Pointer(&code[0]))}
	c.isa.Store(SupportedISA)
	c.emitStubs()
	c.exits.publish()
	c.pages = map[uint64]*page{}
	return c, nil
}

func (c *Code) lock() {
	if c.several {
		c.mu.Lock()
	}
}

func (c *Code) unlock() {
	if c.several {
		c.mu.Unlock()
	}
}

// reset forgets every block. With several engines no CPU runs the code.
func (c *Code) reset() {
	for _, pg := range c.pages {
		// What still points at the page knows that its blocks and
		// links are gone.
		for _, b := range pg.blocks {
			b.dropped = true
		}
		pg.blocks, pg.links = nil, nil
		pg.gen++
	}
	c.pos = c.stubs
	c.pages = map[uint64]*page{}
	c.exits.n = 0
	c.exits.publish()
	c.resets++
	c.full.Store(false)
}

// Full reports whether the code is to start again, which an owner of
// several engines has done once none of their CPUs runs translated code
// (Reset). Until then, an engine that has no room for a block leaves its
// instructions to the reference.
func (c *Code) Full() bool { return c.full.Load() }

// Reset starts the code again: no CPU may run it, nor be in one of its
// engines. Each engine forgets what it knew of the code before it runs
// again.
func (c *Code) Reset() {
	c.lock()
	c.reset()
	c.unlock()
}

// room is how much host code fits before the code has to start again.
func (c *Code) room() int { return len(c.code) - c.pos }

// spare is how much room a code that several engines use asks to start
// again at: the engines go on making blocks until the CPUs are out of the
// code, and leave instructions to the interpreter after that only if
// another block may not fit (blockRoom).
func (c *Code) spare() int { return max(len(c.code)/8, 2*blockRoom) }

// blockRoom is the room that a block is sure to fit in.
const blockRoom = 64 << 10

// close is for an engine that no longer uses the code.
func (c *Code) close() {
	c.lock()
	c.users--
	last := c.users == 0
	c.unlock()
	if last {
		host.UnmapCode(c.code)
	}
}

// An exitTable holds the exits of every block. It grows by whole chunks, so
// that nothing in it ever moves. Engines read the exits that their code
// took without the lock: an exit that code can take was added before the
// code was installed, and published.
type exitTable struct {
	chunks atomic.Pointer[[]*[exitChunk]exitDesc]
	n      int          // added, under the lock
	done   atomic.Int64 // published
}

const exitChunk = 1 << 12

func (x *exitTable) add(d exitDesc) int {
	chunks := x.chunks.Load()
	if chunks == nil || x.n/exitChunk == len(*chunks) {
		var more []*[exitChunk]exitDesc
		if chunks != nil {
			more = append(more, *chunks...)
		}
		more = append(more, new([exitChunk]exitDesc))
		x.chunks.Store(&more)
		chunks = &more
	}
	(*chunks)[x.n/exitChunk][x.n%exitChunk] = d
	x.n++
	return x.n - 1
}

// publish makes the exits added so far those that code may take.
func (x *exitTable) publish() { x.done.Store(int64(x.n)) }

func (x *exitTable) at(id uint64) *exitDesc {
	x.done.Load()
	return &(*x.chunks.Load())[id/exitChunk][id%exitChunk]
}

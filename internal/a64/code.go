//go:build arm64 || amd64

package a64

import (
	"errors"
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
	mu host.Mutex
	// several says that more than one engine uses the code, and so that
	// mu is taken.
	several bool
	users   int // engines that use the code, which the last one unmaps

	code              []byte
	codeBase          uintptr
	pos, stubs        int
	entry, exitCommon uintptr
	// On an ARM64 host the code is in segments: the straight paths of
	// the blocks fill one, from pos up to hotEnd, and the stubs that they
	// branch to on their way out another, from cold up to coldEnd, which
	// the paths' branches reach. next is the first segment that neither
	// had yet.
	hotEnd, cold, coldEnd, next int
	segment                     int // the size of a segment
	// The way of loads and of stores through the stack pointer to the
	// table of pages, on an ARM64 host (translator.stackStub).
	stackLoad, stackStore uintptr
	// landing is where a return of the guest goes on an ARM64 host if
	// the ring of calls has none for it: through exit 0 (xJump), with the
	// guest's address in rT0 (translator.call).
	landing uintptr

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
	c.layout()
	c.exits.add(exitDesc{kind: xJump})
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
	c.layout()
	c.pages = map[uint64]*page{}
	c.exits.n = 0
	c.exits.add(exitDesc{kind: xJump}) // landing's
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
func (c *Code) room() int {
	if segmented {
		return len(c.code) - c.next
	}
	return len(c.code) - c.pos
}

// fits reports whether a block is sure to fit (reserve).
func (c *Code) fits() bool {
	_, ok := c.plan(blockRoom, stubRoom)
	return ok
}

// segmentSize is how much of the code one part of it takes at a time on an
// ARM64 host, the blocks' straight paths or their stubs (Code.hotEnd), at
// most: an eighth of a small code.
const segmentSize = 256 << 10

// The most that the path and the stubs of a block without SVE take: one
// whose path would take more ends before (translator.pass).
const (
	pathRoom = 12 << 10
	stubRoom = 16 << 10
)

// layout makes the code empty, with the first segments for paths and
// stubs, which are all of it on an AMD64 host.
func (c *Code) layout() {
	c.pos, c.hotEnd = c.stubs, len(c.code)
	c.cold, c.coldEnd, c.next = len(c.code), len(c.code), len(c.code)
	if segmented {
		// Every segment must start on an instruction boundary.
		c.segment = max(min(segmentSize, len(c.code)/8), 2*blockRoom) &^ 3
		c.hotEnd = c.stubs + c.segment
		c.cold, c.coldEnd = c.hotEnd, c.hotEnd+c.segment
		c.next = c.coldEnd
	}
}

// A place is where the next block's path and stubs go (Code.pos and
// Code.cold, in their segments).
type place struct{ pos, hotEnd, cold, coldEnd, next int }

// reserve makes room for a block with a path of hot bytes and stubs of
// cold bytes at most, in segments near enough to each other that every
// conditional branch of one reaches every word of the other (1 MiB). It
// reports false if the code is full.
func (c *Code) reserve(hot, cold int) bool {
	p, ok := c.plan(hot, cold)
	if ok {
		c.pos, c.hotEnd, c.cold, c.coldEnd, c.next = p.pos, p.hotEnd, p.cold, p.coldEnd, p.next
	}
	return ok
}

// plan returns where reserve puts a block.
func (c *Code) plan(hot, cold int) (place, bool) {
	p := place{c.pos, c.hotEnd, c.cold, c.coldEnd, c.next}
	if !segmented {
		return p, len(c.code)-c.pos >= hot
	}
	for {
		roomy, coldRoomy := p.hotEnd-p.pos >= hot, p.coldEnd-p.cold >= cold
		near := max(p.hotEnd, p.coldEnd)-min(p.hotEnd, p.coldEnd)+c.segment <= 1<<20
		if roomy && coldRoomy && near {
			return p, true
		}
		if p.next+c.segment > len(c.code) {
			return p, false
		}
		// The part that needs room takes the next segment, or the one
		// that is behind.
		if !roomy || coldRoomy && p.hotEnd < p.coldEnd {
			p.pos, p.hotEnd = p.next, p.next+c.segment
		} else {
			p.cold, p.coldEnd = p.next, p.next+c.segment
		}
		p.next += c.segment
	}
}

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

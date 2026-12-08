//go:build amd64 || arm64

package x64

import (
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
)

// Code is the host code that translators make of the guest's x86-64 code,
// and what each block of it was made from: one translator's own, or that of
// all the CPUs of a guest with several (NewCode, ShareCode), so that what
// one CPU translates the others run too, instead of translating it again.
// What a translator knows of the mappings, where it found code and whether
// it hears of every store into a page stays its own (view).
//
// Code that several translators use changes under its lock, by one at a
// time: blocks are made, a page's blocks compared with it and dropped, and
// jumps patched, while the other CPUs run the code that they found before.
// A block that is dropped stays where it is until the code starts again,
// so that a CPU that is in it, or finds it before it hears, goes on as it
// would have with code of its own. Starting again takes every CPU out of
// translated code first (Full, Reset). The host's memory for it is mapped
// when the first x86-64 program runs.
type Code struct {
	mu sync.Mutex
	// several says that more than one translator uses the code, and so
	// that mu is taken.
	several bool
	users   int  // translators that use the code, which the last one unmaps
	mapped  bool // the host gave memory for it
	failed  bool // the host gave none

	code       []byte
	codeBase   uintptr
	pos, stubs int
	entry      uintptr
	exitCommon uintptr
	fpOn       uintptr // an AArch64 host: the stub that puts the guest's FPCR in place
	// An AArch64 host: the stubs that look the stack's page up in the
	// table, to read and to write.
	stackRead, stackWrite uintptr
	// An AArch64 host: the stub that divides RDX:RAX by a number of 64
	// bits (divide128).
	div128 uintptr
	consts uintptr // an x86-64 host with AVX-512: the constants of zmmConsts

	pages map[uintptr]*page
	exits exitTable
	// probes is the code of the exits that go by way of the jump cache
	// (engine.probe).
	probes map[uint64]uintptr
	resets uint64
	// full says that the code has little room left, and is to start
	// again once no CPU runs it (Reset).
	full atomic.Bool
}

// NewCode makes code for the translators of a guest's CPUs: several says
// that more than one is to use it (ShareCode).
func NewCode(several bool) *Code { return &Code{several: several} }

// ShareCode makes the CPU's translator run code that the translators of
// the guest's other CPUs run too. It is for a CPU whose translator has not
// run yet.
func (c *CPU) ShareCode(code *Code) { c.code = code }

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

// ready maps the code's memory, if no translator did yet, and reports
// whether the host gave it.
func (c *Code) ready() bool {
	c.lock()
	defer c.unlock()
	if c.mapped || c.failed {
		return c.mapped
	}
	size := codeSize
	if mib, err := strconv.Atoi(os.Getenv("ROOMETTE_NATIVE_CODE")); err == nil && mib >= 1 && mib <= 1024 {
		size = min(mib<<20, maxCode)
	}
	code, err := host.MapCode(size)
	if err != nil {
		c.failed = true
		return false
	}
	c.code, c.codeBase, c.mapped = code, uintptr(unsafe.Pointer(&code[0])), true
	c.emitStubs()
	c.pages = map[uintptr]*page{}
	c.probes = map[uint64]uintptr{}
	c.exits.publish()
	return true
}

// reset forgets every block. With several translators no CPU runs the code.
func (c *Code) reset() {
	for _, pg := range c.pages {
		// What still points at the page knows that its blocks and
		// links are gone.
		for _, b := range pg.blocks {
			b.dropped = true
		}
		pg.blocks, pg.links, pg.heads, pg.tails = nil, nil, nil, 0
		pg.gen++
	}
	c.pos = c.stubs
	c.pages = map[uintptr]*page{}
	c.probes = map[uint64]uintptr{}
	c.exits.n = 0
	c.exits.publish()
	c.resets++
	c.full.Store(false)
}

// Full reports whether the code is to start again, which an owner of
// several translators has done once none of their CPUs runs translated
// code (Reset). Until then, a translator that has no room for a block
// leaves its instructions to the interpreter.
func (c *Code) Full() bool { return c.full.Load() }

// Reset starts the code again: no CPU may run it, nor be in one of its
// translators. Each forgets what it knew of the code before it runs again.
func (c *Code) Reset() {
	c.lock()
	if c.mapped {
		c.reset()
	}
	c.unlock()
}

// opened is CPU.Opened.
func (c *Code) opened(mem []byte) {
	c.lock()
	if pg := c.pages[key(mem)]; pg != nil {
		c.unlinkPage(pg)
	}
	c.unlock()
}

// unlinkPage makes the jumps that go straight to a block of the page go to
// the translator again, and returns how many it did. Its caller holds the
// lock.
func (c *Code) unlinkPage(pg *page) int {
	n := len(pg.links)
	for _, id := range pg.links {
		d := c.exits.at(id)
		c.patch(d.site, d.stub)
	}
	pg.links = pg.links[:0]
	return n
}

// room is how much host code fits before the code has to start again.
func (c *Code) room() int { return len(c.code) - c.pos }

// spare is how much room code that several translators use asks to start
// again at: they go on making blocks until the CPUs are out of the code,
// and leave instructions to the interpreter after that only if another
// block may not fit (blockRoom).
func (c *Code) spare() int { return max(len(c.code)/8, 2*blockRoom) }

// blockRoom is the room that a block is sure to fit in.
const blockRoom = 64 << 10

// close is for a translator that no longer uses the code.
func (c *Code) close() {
	c.lock()
	c.users--
	last := c.users == 0 && c.mapped
	c.unlock()
	if last {
		host.UnmapCode(c.code)
	}
}

// install copies host code to the arena and returns its address.
func (c *Code) install(b []byte) uintptr {
	p := c.code[c.pos : c.pos+len(b)]
	host.BeginWrite()
	copy(p, b)
	host.EndWrite(unsafe.Pointer(&p[0]), len(p))
	c.pos += len(p)
	return uintptr(unsafe.Pointer(&p[0]))
}

// An exitTable holds the exits of every block. It grows by whole chunks, so
// that nothing in it ever moves. Translators read the exits that their code
// took without the lock: an exit that code can take was added before the
// code was installed, and published.
type exitTable struct {
	chunks atomic.Pointer[[]*[exitChunk]exitDesc]
	n      int          // added, under the lock
	done   atomic.Int64 // published
}

const exitChunk = 1 << 12

func (t *exitTable) add(d exitDesc) int {
	chunks := t.chunks.Load()
	if chunks == nil || t.n/exitChunk == len(*chunks) {
		var more []*[exitChunk]exitDesc
		if chunks != nil {
			more = append(more, *chunks...)
		}
		more = append(more, new([exitChunk]exitDesc))
		t.chunks.Store(&more)
		chunks = &more
	}
	(*chunks)[t.n/exitChunk][t.n%exitChunk] = d
	t.n++
	return t.n - 1
}

// publish makes the exits added so far those that code may take.
func (t *exitTable) publish() { t.done.Store(int64(t.n)) }

func (t *exitTable) at(id uint64) *exitDesc {
	t.done.Load()
	return &(*t.chunks.Load())[id/exitChunk][id%exitChunk]
}

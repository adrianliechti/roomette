//go:build amd64 || arm64

package x64

import (
	"fmt"
	"os"
	"slices"
	"strconv"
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
	mu host.Mutex
	// several says that more than one translator uses the code, and so
	// that mu is taken.
	several bool
	users   int  // translators that use the code, which the last one unmaps
	mapped  bool // the host gave memory for it
	failed  bool // the host gave none

	code       []byte
	codeBase   uintptr
	pos, stubs int

	// The code is in segments: the straight paths of the blocks fill one,
	// from pos up to hotEnd, and the stubs that they jump to on their way
	// out another, from cold up to coldEnd, so that the paths of blocks
	// that run follow each other in the code. next is the first segment
	// that neither had yet.
	hotEnd, cold, coldEnd, next int
	segment, coldSegment        int // the sizes of the two parts' segments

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
	// An AArch64 host: where a return of the guest goes if the ring of
	// calls has none for it, through exit 0 (xJump), with the guest's
	// address in hA (translator.guestRet).
	landing uintptr
	// An AArch64 host: the way in for the kernel's compiled code
	// (CPU.Native).
	native uintptr

	// An x86-64 host where faults of translated code can be handled: the
	// budget is in the host's stack pointer, a fault of the look at the
	// budget's region leaves for the engine (budgetFault), and sites has
	// where each block looks, in the order of the code.
	faulting bool
	unwatch  func()
	sites    []budgetSite
	// On an x86-64 host, where a jump to a block of another page goes
	// while its link slot is not filled (linkSlots), how many such jumps
	// there are, how many of the slots go there in the tables that an
	// engine runs with (tables.readyLinks), and the engines that do.
	linkResolver uintptr
	linkCount    uint32
	linkReady    uint32
	engines      []*engine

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

// A budgetSite is where a block of an x86-64 host looks at the budget's
// region, and the exit that a fault there takes (Code.faulting). Where the
// block has halves of ZMM registers in host registers by then, sig is the
// signature of its plan (zplan.sig), else zero.
type budgetSite struct {
	at  uintptr
	id  uint32
	sig uint64
}

// faultInfo is what slotInfo has after a fault of translated code: no exit's
// number.
const faultInfo = -1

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
	c.hotEnd = len(code) // the engine's own stubs, before the blocks' segments
	c.watch()
	c.emitStubs()
	c.layout()
	c.linkCount = 1 // slot 0 is no jump's (callRing)
	c.pages = map[uintptr]*page{}
	c.probes = map[uint64]uintptr{}
	c.ownExits()
	return true
}

// ownExits adds the exits that are not a block's: number 0 is landing's, and
// linkExit linkResolver's.
func (c *Code) ownExits() {
	c.exits.add(exitDesc{kind: xJump})
	c.exits.add(exitDesc{kind: xLink})
	c.exits.publish()
}

const linkExit = 1

// newLink takes the link slot of one more jump, unless all are taken. Its
// caller holds the lock.
func (c *Code) newLink() (uint32, bool) {
	if !c.moreLinks() {
		return 0, false
	}
	c.linkCount++
	return c.linkCount - 1, true
}

// moreLinks reports whether there is a link slot to take, and sees to it
// that it leads to the resolver, and those before it.
func (c *Code) moreLinks() bool {
	if c.linkCount < c.linkReady {
		return true
	}
	if c.linkReady == linkSlots {
		return false
	}
	c.linkReady += linkChunk
	for _, e := range c.engines {
		e.tables.readyLinks(c.linkReady)
	}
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
		pg.blocks, pg.far, pg.links, pg.heads, pg.tails = nil, nil, nil, nil, 0
		pg.index.Reset()
		pg.gen.Add(1)
	}
	c.layout()
	c.sites = c.sites[:0]
	c.linkCount = 1
	c.pages = map[uintptr]*page{}
	c.probes = map[uint64]uintptr{}
	c.exits.n = 0
	c.ownExits()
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
func (c *Code) room() int {
	if segmented {
		return len(c.code) - c.next
	}
	return len(c.code) - c.pos
}

// fits reports whether a block is sure to fit (reserve).
func (c *Code) fits() bool {
	_, ok := c.plan(blockRoom, blockRoom)
	return ok
}

// layout makes the code empty, with the first segments for paths and
// stubs, or all of it for both where they do not lie apart.
func (c *Code) layout() {
	c.pos, c.hotEnd = c.stubs, len(c.code)
	c.cold, c.coldEnd, c.next = len(c.code), len(c.code), len(c.code)
	if segmented {
		c.segment = max(min(segmentSize, len(c.code)/8), 2*blockRoom)
		c.coldSegment = max(c.segment/coldShare, blockRoom)
		c.hotEnd = c.stubs + c.segment
		c.cold, c.coldEnd = c.hotEnd, c.hotEnd+c.coldSegment
		c.next = c.coldEnd
	}
}

// A spot is where the next block's path and stubs go (Code.pos and
// Code.cold, in their segments).
type spot struct{ pos, hotEnd, cold, coldEnd, next int }

// reserve makes room for a block with a path of hot bytes and stubs of
// cold bytes at most. It reports false if the code is full.
func (c *Code) reserve(hot, cold int) bool {
	p, ok := c.plan(hot, cold)
	if ok {
		c.pos, c.hotEnd, c.cold, c.coldEnd, c.next = p.pos, p.hotEnd, p.cold, p.coldEnd, p.next
	}
	return ok
}

// plan returns where reserve puts a block. Where the stubs do not lie
// apart, a block's are among its hot bytes.
func (c *Code) plan(hot, cold int) (spot, bool) {
	p := spot{c.pos, c.hotEnd, c.cold, c.coldEnd, c.next}
	if !segmented {
		return p, len(c.code)-c.pos >= hot
	}
	for {
		roomy, coldRoomy := p.hotEnd-p.pos >= hot, p.coldEnd-p.cold >= cold
		near := max(p.hotEnd, p.coldEnd)-min(p.hotEnd-c.segment, p.coldEnd-c.coldSegment) <= segmentsNear
		if roomy && coldRoomy && near {
			return p, true
		}
		// The part that needs room takes the next segment, or the one
		// that is behind.
		hotMoves := !roomy || coldRoomy && p.hotEnd < p.coldEnd
		size := c.coldSegment
		if hotMoves {
			size = c.segment
		}
		if p.next+size > len(c.code) {
			return p, false
		}
		if hotMoves {
			p.pos, p.hotEnd = p.next, p.next+size
		} else {
			p.cold, p.coldEnd = p.next, p.next+size
		}
		p.next += size
	}
}

// spare is how much room code that several translators use asks to start
// again at: they go on making blocks until the CPUs are out of the code,
// and leave instructions to the interpreter after that only if another
// block may not fit (blockRoom).
func (c *Code) spare() int { return max(len(c.code)/8, 2*blockRoom) }

// blockRoom is the room that a block is sure to fit in, and probeRoom
// that a probe of the jump cache does (engine.probeStub).
const (
	blockRoom = 64 << 10
	probeRoom = 1 << 10
)

// close is for a translator that no longer uses the code.
func (c *Code) close(e *engine) {
	c.lock()
	c.users--
	c.engines = slices.DeleteFunc(c.engines, func(o *engine) bool { return o == e })
	last := c.users == 0 && c.mapped
	c.unlock()
	if last {
		if c.unwatch != nil {
			c.unwatch()
		}
		host.UnmapCode(c.code)
	}
}

// install copies host code to the arena and returns its address.
func (c *Code) install(b []byte) uintptr {
	if c.pos+len(b) > c.hotEnd {
		panic(fmt.Sprintf("x64: %d bytes of code, more than the %d that its segment has left", len(b), c.hotEnd-c.pos))
	}
	p := c.code[c.pos : c.pos+len(b)]
	host.BeginWrite()
	copy(p, b)
	host.EndWrite(unsafe.Pointer(&p[0]), len(p))
	c.pos += len(p)
	return uintptr(unsafe.Pointer(&p[0]))
}

// installCold is install for stubs, in their segment (Code.cold).
func (c *Code) installCold(b []byte) uintptr {
	if c.cold+len(b) > c.coldEnd {
		panic(fmt.Sprintf("x64: %d bytes of stubs, more than the %d that their segment has left", len(b), c.coldEnd-c.cold))
	}
	p := c.code[c.cold : c.cold+len(b)]
	host.BeginWrite()
	copy(p, b)
	host.EndWrite(unsafe.Pointer(&p[0]), len(p))
	c.cold += len(p)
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

//go:build arm64 || amd64

package roomette

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/a64"
	"github.com/adrianliechti/roomette/internal/host"
	"github.com/adrianliechti/roomette/internal/x64"
)

// Both execution paths use the register frame and event record owned by Linux.
type native struct {
	ram     []byte
	fast    *a64.Engine
	ref     *a64.Interpreter
	x86     *x64.CPU
	fullISA bool
	// native has the kernel's code run the translated code itself, or no
	// longer, if the host lets it (a64.Engine.Native).
	native func(on bool)
	// nativeX64 is the same for the translator of x86-64 guests, which has
	// a way in once it ran (x64.CPU.Native): runX64 calls it until it
	// reports that it is done.
	nativeX64 func() bool
	steps     uint64
	timed     bool
	guest     time.Duration
	began     time.Time

	// For a guest with several CPUs, whose translators have to hear of
	// each other (siblings).
	others *siblings
	id     int
	// g is held by whoever calls the CPU's translators: the CPU while it
	// runs guest code, the kernel's calls for it, and another CPU that
	// answers for it what it was asked while it does neither. The
	// kernel's code takes it too, where it runs the translators' code
	// itself (a64.Engine.Native, x64.CPU.Native). Its Asked says that asks
	// is not empty.
	g     host.Gate
	irq   atomic.Uint64 // where the kernel keeps the CPU's interrupts
	inbox sync.Mutex
	// +checklocks:inbox
	asks    []ask
	spare   []ask // room for asks, which whoever holds g has
	urged   [64]urged
	patient [64]patience
	// The pages whose word has a bit of this CPU's that the CPU takes
	// away itself: the pages that its translators got an entry to store
	// through, by translator, and those that its interpreters are storing
	// into.
	opened  [2]map[uint32]struct{}
	touched []uint32
	// What each page of touched had before the interpreter stored into
	// it, if another CPU runs code from the page as it is, and pages to
	// keep the next ones in.
	before, spare4k [][]byte
	// What the CPU asked of the others: to store through their
	// translators again, to look at their code again, to look at what
	// changed in a page, how often that had one leave the guest's code,
	// and how often it had them all wait.
	shuts, looks, changes, kicks, alones uint64
}

func nativeAvailable() bool { return a64.Available() }

// siblings are the CPUs of one guest, each with translators of its own,
// which run the guest's code at the same time. A translator keeps code from
// a page of the guest's memory for as long as it hears of every store into
// the page, and translated code stores into pages without anyone's hearing
// of it. So each page has a word that says what the CPUs do with it:
//
//   - tight: the CPU runs code that it made from the page without a look
//     at what the page has now.
//   - open: the CPU's translated code has an entry to store into the page
//     through, and nobody hears of those stores.
//   - storing: one of the CPU's interpreters runs an instruction that
//     stores into the page.
//
// No CPU waits for another. A CPU sets its own bit and then looks at the
// others', so that of two CPUs which set one each at least one sees the
// other's:
//
//   - A CPU that is about to store into a page which others are tight on
//     leaves the store to its interpreter, which looks at what the store
//     changed, and tells them afterwards if that is bytes which some CPU
//     made a block from (post). Each looks, before it starts another
//     block, whether a block of its own is of bytes that changed: if none
//     is, it stays tight. So a thread that writes new code beside code
//     that other CPUs run costs them nothing, and itself a store that is
//     not translated code's, as in QEMU.
//   - After many such stores into a page in a row the CPU takes an entry
//     to store through after all: the others are told to look at their
//     code before they run it again, and are no longer tight. That is also
//     what becomes of a page whose code changed under a CPU, and of one
//     that was code once and is data now.
//   - A CPU that would be tight, and finds one that stores unheard, is not
//     tight: it compares each block with the page before each time that it
//     runs the block, and has the other store through its translator
//     again, so that it may be tight the next time.
//
// A block that a CPU is in when another stores is finished as it was, as
// on a processor, and so may be one that a CPU starts while the other's
// instruction that stores is not over.
//
// What a CPU is asked, it does before it starts another block of the
// guest's code: an ask raises an interrupt that the kernel ignores, which
// translated code looks for at the start of each block and leaves for. A
// CPU that runs no guest code has the asking CPU do it in its place. Either
// way one goroutine at a time is in a CPU's translators: who holds the
// CPU's lock, which a CPU holds from where it enters the guest's code to
// where it leaves it. Nothing changes what a translator knows while it is
// in the middle of something.
type siblings struct {
	base  uintptr // where the host has the guest's memory
	ram   []byte
	cpus  atomic.Pointer[[]*native] // all of them
	pages []atomic.Uint64           // by page of the guest's memory
	// code says of which 64 bytes of a page some CPU made a block: one
	// that stores into the page tells the others only if it changed
	// some of those. A bit that is set stays.
	code []atomic.Uint64
	// words is what pages and code are in: memory of the host's that
	// costs nothing until it is written, which most of it never is, and
	// that is none of the Go heap's, whose collector would take it for
	// memory in use.
	words []byte
	done  <-chan struct{} // closed when the guest ends
	// lone is held by the CPU that runs alone (alone), and by one that
	// joins; alone says that one waits to.
	lone  sync.Mutex
	alone atomic.Int32
	// fast and x86 are the code of the CPUs' translators of AArch64 code
	// and of x86-64 code, which all of them run (a64.Code, x64.Code),
	// unless ROOMETTE_NATIVE_SHARE is 0.
	fast *a64.Code
	x86  *x64.Code
}

// The bits of a page's word: 16 of each kind, one for each CPU.
const (
	tightBits = 0  // the CPU runs its code from the page as it is
	fastBits  = 16 // the CPU's translated AArch64 code stores into the page
	x86Bits   = 32 // its translated x86-64 code does
	refBits   = 48 // one of its interpreters is storing into the page
)

// The entries of native.opened.
const (
	openFast = iota
	openX86
)

// kick is the interrupt that has a CPU leave the guest's code for what it
// was asked: one that CPUs of the kernel send each other to wake up, and
// that means nothing else to the kernel (IPI_KICK).
const kick = 1 << 27

// An ask is what one CPU wants of another for a page.
type ask struct {
	page uint32
	what uint8
}

const (
	askLook    = iota // nothing leads to the page's code until the page is looked at
	askShut           // no entry to store through
	askChanged        // the same as askLook, if a block is of bytes that changed
)

// How many stores into a page in a row a CPU leaves to its interpreter for
// the CPUs that run the page's code, before it takes an entry to store
// into the page through: of stores that the others had to look at for, and
// of all.
const (
	patientAsks   = 256
	patientStores = 1024
)

func newSiblings(ram []byte, done <-chan struct{}) (*siblings, error) {
	pages := len(ram) >> 12
	words, err := host.Reserve(uint64(16*pages+1<<16-1) &^ (1<<16 - 1))
	if err == nil {
		if err = host.Commit(words); err != nil {
			host.Release(words)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("guest CPUs: %w", err)
	}
	word := func(i int) *atomic.Uint64 { return (*atomic.Uint64)(unsafe.Pointer(&words[8*i])) }
	s := &siblings{base: uintptr(unsafe.Pointer(&ram[0])), ram: ram, words: words, done: done,
		pages: unsafe.Slice(word(0), pages), code: unsafe.Slice(word(pages), pages)}
	s.cpus.Store(&[]*native{})
	return s, nil
}

// close gives back what newSiblings took, once no CPU runs any more.
func (s *siblings) close() { host.Release(s.words) }

func (s *siblings) index(page []byte) uint32 {
	return uint32((uintptr(unsafe.Pointer(&page[0])) - s.base) >> 12)
}

func (s *siblings) page(i uint32) []byte { return s.ram[uint64(i)<<12:][:1<<12] }

// join makes n one of the CPUs.
func (s *siblings) join(n *native) {
	if n.fast == nil {
		return // no translators, and so none anywhere
	}
	s.lone.Lock()
	defer s.lone.Unlock()
	cpus := *s.cpus.Load()
	n.others, n.id = s, len(cpus)
	n.g.Alone = &s.alone
	n.fast.SetGate(&n.g)
	n.x86.SetGate(&n.g)
	n.fast.Watch(func(page []byte) bool {
		n.x86.Shut(page)
		return n.keeping(page, x86Bits)
	}, n.said, func() { n.closed(openFast, fastBits) })
	n.x86.Watch(func(page []byte) bool {
		n.fast.Stored(page)
		return n.storing(page, openX86, x86Bits)
	}, func(page []byte) bool {
		n.fast.Shut(page)
		return n.keeping(page, fastBits)
	}, func() { n.closed(openX86, x86Bits) }, n.settle)
	// The interpreters of both guests store through one memory, which
	// tells the AArch64 translator itself.
	n.ref.SetForeign(func(page []byte) bool {
		n.x86.Stored(page)
		n.touching(page)
		return false
	})
	n.ref.Settled(n.settle)
	n.fast.SetForeign(func(page []byte) bool {
		return n.x86.Stored(page) || n.storing(page, openFast, fastBits)
	})
	n.fast.Covers(n.covered)
	n.x86.Covers(n.covered)
	// The CPUs' translated code that stores into a page unheard takes
	// the branches that one CPU made to go straight to another block of
	// the page, if they run the same code: there are none while it does,
	// nor while an interpreter stores into the page.
	open := func(page []byte) bool {
		word := s.pages[s.index(page)].Load()
		return n.besides(word, fastBits)|n.besides(word, x86Bits)|n.besides(word, refBits) != 0
	}
	n.fast.Linkable(open)
	n.x86.Linkable(open)
	n.ref.Space().OnAlone(n.alone)
	cpus = append(slices.Clone(cpus), n)
	s.cpus.Store(&cpus)
}

// enter begins a stretch of the guest's code on the CPU whose state is at
// cpu, or a call of the kernel for the CPU's translators (cpu is 0 then).
//
// It takes the CPU's lock if there are other CPUs, and leave gives it up,
// which checklocks cannot follow.
//
// +checklocksignore
func (n *native) enter(cpu uint64) {
	s := n.others
	if s == nil {
		return
	}
	if cpu != 0 && n.irq.Load() == 0 {
		n.irq.Store(n.irqWord(cpu))
	}
	// A CPU that waits to run alone has the others out of the guest's
	// code sooner if none begins.
	if s.alone.Load() != 0 {
		s.lone.Lock()
		s.lone.Unlock()
	}
	n.g.Lock()
	n.serve()
}

// leave ends what enter began.
func (n *native) leave() {
	if n.others == nil {
		return
	}
	n.settle()
	n.release()
}

// release gives the CPU's lock up. Whoever holds it does what the CPU was
// asked meanwhile, and so does whoever finds, having given it up, that
// nobody else has taken it since: an ask that found the lock held is not
// left over.
//
// It gives the lock up and may take it again (TryLock), which checklocks
// cannot follow.
//
// +checklocksignore
func (n *native) release() {
	for {
		n.g.Unlock()
		if !n.g.Asked.Load() || !n.g.TryLock() {
			return
		}
		n.serve()
	}
}

// serve does what the CPU was asked. Its caller holds the CPU's lock.
func (n *native) serve() {
	for n.g.Asked.Load() {
		n.inbox.Lock()
		asks := n.asks
		n.asks = n.spare[:0]
		n.g.Asked.Store(false)
		n.inbox.Unlock()
		for _, a := range asks {
			n.do(a)
		}
		n.spare = asks[:0]
	}
}

// do is serve for one ask.
func (n *native) do(a ask) {
	s := n.others
	page, word := s.page(a.page), &s.pages[a.page]
	switch a.what {
	case askShut:
		n.fast.Shut(page)
		n.x86.Shut(page)
		word.And(^(1<<(fastBits+n.id) | 1<<(x86Bits+n.id)))
	case askChanged:
		// Tight for as long as one of the translators is.
		if fast, x86 := n.fast.Changed(page), n.x86.Changed(page); fast || x86 {
			break
		}
		fallthrough
	case askLook:
		n.fast.Stored(page)
		n.x86.Stored(page)
		word.And(^(1 << (tightBits + n.id)))
	}
}

// post has each CPU of a set take back what it does with a page: its
// entries to store through, or its code as it is, or that only if the code
// is of what changed. A CPU that is in the guest's code does so before it
// starts another block, and one that is not has done so when post returns:
// post reports whether that is all of them.
func (n *native) post(set uint64, page uint32, what uint8) (done bool) {
	a := ask{page: page, what: what}
	done = true
	for _, o := range *n.others.cpus.Load() {
		if o == n || set&(1<<o.id) == 0 {
			continue
		}
		if o.g.TryLock() {
			// It runs no code of the guest's: it need not go on
			// running the page's as it is, and looks when it does.
			if a.what == askChanged {
				a.what = askLook
			}
			o.do(a)
			a.what = what
			o.serve()
			o.release()
			continue
		}
		o.inbox.Lock()
		if last := len(o.asks) - 1; last < 0 || o.asks[last] != a {
			o.asks = append(o.asks, a)
		}
		o.g.Asked.Store(true)
		o.inbox.Unlock()
		// Whoever holds the lock sees the ask before it lets go, or the
		// CPU does before it runs the guest's code again (enter); a
		// CPU that runs it now leaves it for the interrupt.
		if o.g.TryLock() {
			o.serve()
			o.release()
			continue
		}
		o.kick()
		n.kicks++
		done = false
	}
	return done
}

// kick has the CPU leave the guest's code soon, if it runs any.
func (n *native) kick() {
	if word := n.irq.Load(); word != 0 && word%4 == 0 && word <= uint64(len(n.ram))-4 {
		if at := (*uint32)(unsafe.Pointer(&n.ram[word])); atomic.LoadUint32(at)&kick == 0 {
			atomic.OrUint32(at, kick)
		}
	}
}

// besides is the bits of one kind in a page's word, but for the CPU's own.
func (n *native) besides(word uint64, kind int) uint64 {
	return word >> kind & (1<<MaxCPUs - 1) &^ (1 << n.id)
}

// storing is for a page that one of the CPU's translators is about to give
// its code an entry to store through. It reports whether the store is the
// interpreter's to make instead, for the CPUs that run code from the page
// as they found it. If not, those look at their code again before they run
// more of it.
func (n *native) storing(page []byte, list, kind int) (leave bool) {
	s := n.others
	i := s.index(page)
	word, mine := &s.pages[i], uint64(1)<<(kind+n.id)
	old := word.Load()
	if old&mine != 0 {
		return false // as before: no CPU is tight that sees the bit
	}
	if n.besides(old, tightBits) != 0 && n.wait(i) {
		return true
	}
	if n.opened[list] == nil {
		n.opened[list] = map[uint32]struct{}{}
	}
	n.opened[list][i] = struct{}{}
	old = word.Or(mine)
	if s.code[i].Load() != 0 {
		// A page that no block was begun in has no branches straight
		// to one: a translator marks the bytes of a block (covered)
		// before it looks at this word (Linkable), and this CPU looks at
		// the marks after it set its bit in the word.
		n.fast.Opened(page)
		n.x86.Opened(page)
	}
	if tight := n.besides(old, tightBits); tight != 0 {
		n.looks++
		n.post(tight, i, askLook)
	}
	return false
}

// patience is a page that the CPU leaves stores into to its interpreter.
type patience struct {
	page uint32
	n    uint16        // how many in a row
	asks uint16        // and how many of them the other CPUs had to look at for
	last time.Duration // when the last one was, since the CPU began
}

// wait reports whether the CPU leaves another store into a page to its
// interpreter, for the CPUs that run the page's code: not after too many
// in a row. A program that keeps storing into such a page does so through
// an entry then, and the others compare their code with the page each time
// before they run it.
func (n *native) wait(page uint32) bool {
	e := &n.patient[page%uint32(len(n.patient))]
	now := time.Since(n.began)
	if e.page != page || now-e.last > time.Millisecond {
		*e = patience{page: page}
	}
	e.last = now
	if e.n == patientStores || e.asks >= patientAsks {
		*e = patience{page: page}
		return false
	}
	e.n++
	return true
}

// keeping is for a page that one of the CPU's translators would keep code
// from as it is. It reports whether it may: no other CPU stores into the
// page unheard then, and neither does this CPU's other translator, whose
// bits are of the kind that is given. If one does, it is asked to store
// through its translator again, and the code is compared with the page
// each time before it runs.
func (n *native) keeping(page []byte, other int) bool {
	s := n.others
	i := s.index(page)
	word, mine := &s.pages[i], uint64(1)<<(tightBits+n.id)
	if own := uint64(1) << (other + n.id); word.Load()&own != 0 {
		word.And(^own)
	}
	for again := false; ; again = true {
		// A look first: the word of a page that several CPUs would
		// keep, and none may, is not theirs to write in turn.
		old := word.Load()
		open := n.besides(old, fastBits) | n.besides(old, x86Bits)
		if open|n.besides(old, refBits) == 0 {
			old = word.Or(mine)
			open = n.besides(old, fastBits) | n.besides(old, x86Bits)
			if open|n.besides(old, refBits) == 0 {
				return true
			}
			// The bit may be that of the CPU's other translator,
			// which stays tight.
			if old&mine == 0 {
				word.And(^mine)
			}
		}
		// An interpreter is done after its instruction. A translator
		// is asked, and if none of them is in the guest's code, that
		// was all.
		if open == 0 || again || !n.urge(i) {
			return false
		}
		n.shuts++
		if !n.post(open, i, askShut) {
			return false
		}
	}
}

// urged is a page that the CPU asked others not to store into unheard.
type urged struct {
	page uint32
	n    uint8         // how often of late
	skip uint32        // how often it is not to ask before it asks again
	last time.Duration // when it last asked, since the CPU began
}

// urge reports whether the CPUs that store into a page unheard are to be
// asked now to store through their translators. One that goes on storing
// has an entry again at once, and whoever runs code from the page looks at
// all of it again each time: so a CPU asks less and less often for a page
// that it keeps asking for, and runs the page's code as it finds it in
// between.
func (n *native) urge(page uint32) bool {
	e := &n.urged[page%uint32(len(n.urged))]
	if e.page == page && e.skip > 0 {
		e.skip--
		return false
	}
	now := time.Since(n.began)
	if e.page != page || now-e.last > time.Millisecond {
		*e = urged{page: page}
	}
	e.last = now
	if e.n < 10 {
		e.n++
	}
	e.skip = 1<<e.n - 2
	return true
}

// covered is for the bytes of a page that one of the CPU's translators
// made a block from.
func (n *native) covered(page []byte, from, to int) {
	s := n.others
	if mask := pieces(from, to); s.code[s.index(page)].Load()&mask != mask {
		s.code[s.index(page)].Or(mask)
	}
}

// pieces is the bits of siblings.code for the bytes from from to to of a
// page.
func pieces(from, to int) uint64 {
	if to <= from {
		return 0
	}
	return ^uint64(0) << (from >> 6) & (^uint64(0) >> (63 - (to-1)>>6))
}

// said is for a place in a page where the guest says there is new code, on
// this CPU: the others whose code may be there look at what changed, and
// so does the translator of the other guest.
func (n *native) said(page []byte, off uint64) {
	s := n.others
	n.x86.Stored(page)
	i := s.index(page)
	if tight := n.besides(s.pages[i].Load(), tightBits); tight != 0 && s.code[i].Load()&(1<<(off>>6)) != 0 {
		n.changes++
		n.post(tight, i, askChanged)
	}
}

// closed is for a translator that has no entry left to store through.
func (n *native) closed(list, kind int) {
	s := n.others
	mine := ^(uint64(1) << (kind + n.id))
	for i := range n.opened[list] {
		s.pages[i].And(mine)
	}
	clear(n.opened[list])
}

// touching is for a page that one of the CPU's interpreters is about to
// store into: no CPU takes the page for what it is until the instruction is
// over (settle).
func (n *native) touching(page []byte) {
	s := n.others
	i := s.index(page)
	word, mine := &s.pages[i], uint64(1)<<(refBits+n.id)
	if word.Load()&mine != 0 {
		return
	}
	// What the page has now, if another CPU runs code from it as it
	// is: what the instruction changes says whether that CPU has to
	// look.
	var before []byte
	if n.besides(word.Or(mine), tightBits) != 0 {
		if last := len(n.spare4k) - 1; last >= 0 {
			before, n.spare4k = n.spare4k[last], n.spare4k[:last]
		} else {
			before = make([]byte, 1<<12)
		}
		copy(before, page)
	}
	n.touched, n.before = append(n.touched, i), append(n.before, before)
}

// settle is for the end of an instruction that one of the CPU's
// interpreters ran: what it stored is there, and the CPUs that run code
// from a page which it stored into look at what changed, if that is bytes
// which a block was made from.
func (n *native) settle() {
	if len(n.touched) == 0 {
		return
	}
	s := n.others
	mine := uint64(1) << (refBits + n.id)
	for k, i := range n.touched {
		before := n.before[k]
		tight := n.besides(s.pages[i].And(^mine), tightBits)
		if tight != 0 && (before == nil || s.code[i].Load()&changed(before, s.page(i)) != 0) {
			n.changes++
			if e := &n.patient[i%uint32(len(n.patient))]; e.page == i {
				e.asks++
			}
			n.post(tight, i, askChanged)
		}
		if before != nil {
			n.spare4k = append(n.spare4k, before)
		}
	}
	n.touched, n.before = n.touched[:0], n.before[:0]
}

// changed is the bits of siblings.code for the bytes that two pages differ
// in.
func changed(a, b []byte) (mask uint64) {
	if bytes.Equal(a, b) {
		return 0
	}
	for i := range uint(64) {
		if !bytes.Equal(a[i<<6:][:64], b[i<<6:][:64]) {
			mask |= 1 << i
		}
	}
	return mask
}

// alone runs f while no other CPU runs the guest's code: for an
// instruction that is to be atomic and that the host has none for.
func (n *native) alone(f func()) {
	s := n.others
	n.release()
	n.alones++
	s.alone.Add(1)
	s.lone.Lock()
	cpus := *s.cpus.Load()
	for _, o := range cpus {
		if !o.g.TryLock() {
			o.kick()
			o.g.Lock()
		}
	}
	n.serve()
	f()
	s.alone.Add(-1)
	for _, o := range cpus {
		if o != n {
			o.release()
		}
	}
	s.lone.Unlock()
}

// newTier makes a CPU's tier on the guest's memory, whose counter reads
// clock (a64.Interpreter.SetClock).
//
// The CPUs of a guest with several, others, run the code that any of their
// translators made (a64.Code, x64.Code), unless ROOMETTE_NATIVE_SHARE is 0:
// then each translates what it runs for itself.
func newTier(ram []byte, clock func() uint64, others *siblings) (*native, error) {
	n := &native{ram: ram, fullISA: true, timed: os.Getenv("ROOMETTE_NATIVE_STATS") != "", began: time.Now()}
	if os.Getenv("ROOMETTE_NATIVE") != "0" && nativeAvailable() {
		size := a64.CodeSize
		if mib, err := strconv.Atoi(os.Getenv("ROOMETTE_NATIVE_CODE")); err == nil {
			size = mib << 20
		}
		var err error
		if others == nil || !shareCode() {
			n.fast, err = a64.New(ram, size)
		} else {
			if others.fast == nil {
				others.fast, err = a64.NewCode(size, true)
			}
			if err == nil {
				n.fast = a64.NewWith(ram, others.fast)
			}
		}
		if err != nil {
			return nil, err
		}
		n.fast.Timed = n.timed
		if n.timed {
			n.fast.Stats.Steps = map[uint32]uint64{}
		}
		if os.Getenv("ROOMETTE_NATIVE_STATS") == "2" {
			n.fast.Stats.StepWords = map[uint32]uint64{}
		}
	}
	n.ref = a64.NewInterpreter(ram, n.fast)
	n.x86 = x64.New(ram, n.ref.Space())
	if n.fast != nil && others != nil && shareCode() {
		if others.x86 == nil {
			others.x86 = x64.NewCode(true)
		}
		n.x86.ShareCode(others.x86)
	}
	n.ref.SetClock(clock)
	n.x86.SetClock(clock)
	if n.fast != nil {
		n.x86.EnableNative()
		n.x86.Timed(n.timed, os.Getenv("ROOMETTE_NATIVE_STATS") == "2")
		// The two translators hear of each other: a page that the one
		// has code from takes no store of the other's translated code
		// that the one does not hear of. Translated AArch64 code leaves
		// such a store to the interpreter; translated x86-64 code makes
		// it, after the other translator has heard, and no longer once
		// the other would run its code from the page again.
		n.ref.SetForeign(n.x86.Stored)
		n.fast.Watch(func(page []byte) bool {
			n.x86.Shut(page)
			return true
		}, nil, nil)
		n.x86.Watch(func(page []byte) bool {
			n.fast.Stored(page)
			return false
		}, nil, nil, nil)
	}
	return n, nil
}

// shareCode says whether the CPUs of a guest run the code that any of them
// translated: unless ROOMETTE_NATIVE_SHARE is 0.
func shareCode() bool { return os.Getenv("ROOMETTE_NATIVE_SHARE") != "0" }

// trim gives back the memory of the translators' tables, for a CPU that is
// idle (vcpu.idle).
func (n *native) trim() {
	if n.fast != nil {
		n.fast.Trim()
	}
	n.x86.Trim()
}

func (n *native) close() {
	if n.timed {
		reportX64(n.x86.Translated())
	}
	n.x86.Close()
	if n.fast != nil {
		if n.timed {
			reportNative(n.fast)
		}
		n.fast.Close()
	}
	if n.timed {
		if n.x86.NativeInstructions != 0 {
			fmt.Fprintf(os.Stderr, "native: %d x86-64 instructions in translated blocks\n", n.x86.NativeInstructions)
		}
		fmt.Fprintf(os.Stderr, "native: %d interpreted instructions, %.2f s in guest execution, %.2f s in kernel and host\n", n.steps, n.guest.Seconds(), (time.Since(n.began) - n.guest).Seconds())
		if n.others != nil {
			fmt.Fprintf(os.Stderr, "native: CPU %d asked the others %d times to store through their translators, %d times to look at their code again and %d times to look at what changed, which %d times had one leave the guest's code; it ran alone %d times\n",
				n.id, n.shuts, n.looks, n.changes, n.kicks, n.alones)
		}
	}
}

// The translators of AArch64 and of x86-64 code each know the mappings of
// the address space that runs, and keep what they know of a few others, by
// where their page tables are (internal/a64, Engine.use): the kernel tells
// them, when it switches to one of those again, whether anything of it
// changed meanwhile (kw_switch_pgd), and flushes the one that its struct
// kw_cpu names. The interpreters know one address space at a time, and
// forget it when they see another.

// addressSpace is the one that the kernel has for the CPU whose state is at
// cpu: where its physical memory starts and where its page tables do.
func (n *native) addressSpace(cpu uint64) (base, pgd uint64) {
	c := n.ram[cpu:][:16]
	return binary.LittleEndian.Uint64(c), binary.LittleEndian.Uint64(c[8:])
}

func (n *native) runX64(cpu, regs uint64) uint64 {
	ev := n.runX86(cpu, regs)
	if n.nativeX64 != nil && n.nativeX64() {
		n.nativeX64 = nil
	}
	if s := n.others; s != nil && s.x86 != nil && s.x86.Full() {
		// Code that all the CPUs run starts again once none of them
		// does.
		n.alone(s.x86.Reset)
	}
	return ev
}

func (n *native) runX86(cpu, regs uint64) uint64 {
	if !n.timed {
		return n.x86.Run(cpu, regs)
	}
	start := time.Now()
	b := n.ram[cpu+24:]
	budget := binary.LittleEndian.Uint64(b)
	before := n.x86.NativeInstructions
	ev := n.x86.Run(cpu, regs)
	n.steps += budget - binary.LittleEndian.Uint64(b) - (n.x86.NativeInstructions - before)
	n.guest += time.Since(start)
	return ev
}

// irqWord is where the kernel keeps the interrupts that are pending for the
// CPU whose state is at cpu, or 0.
func (n *native) irqWord(cpu uint64) uint64 {
	return binary.LittleEndian.Uint64(n.ram[cpu+16:])
}

// pending says whether the word at an address has an interrupt, as the
// guest CPUs look at it before they run an instruction.
func (n *native) pending(word uint64) bool {
	return word != 0 && atomic.LoadUint32((*uint32)(unsafe.Pointer(&n.ram[word:][:4][0]))) != 0
}

// interrupt is the event of a guest CPU that found an interrupt pending
// before it ran an instruction.
const interrupt = 6

// interrupted is what a guest CPU reports that found an interrupt pending
// before it ran an instruction: the event, in the CPU's state too.
func (n *native) interrupted(cpu uint64) uint64 {
	event := n.ram[cpu+40:][:24]
	clear(event)
	binary.LittleEndian.PutUint32(event, interrupt)
	return interrupt
}

// kicked reports whether the event that the CPU left the guest's code with
// was the interrupt of another CPU's ask and nothing else, and takes that
// interrupt back if so: the CPU has nothing to tell the kernel.
func (n *native) kicked(cpu, event uint64) bool {
	if event != interrupt || n.others == nil {
		return false
	}
	word := n.irqWord(cpu)
	return word != 0 && word%4 == 0 && word <= uint64(len(n.ram))-4 &&
		atomic.CompareAndSwapUint32((*uint32)(unsafe.Pointer(&n.ram[word])), kick, 0)
}

// flush tells both guests' translators that the kernel changed mappings
// of the address space that the CPU whose state is at cpu has.
func (n *native) flush(cpu, start, end uint64) {
	n.enter(0)
	base, pgd := n.addressSpace(cpu)
	n.ref.FlushSpace(pgd, start, end)
	n.x86.FlushSpace(base, pgd, start, end)
	n.leave()
}

// reportX64 prints what the translator of x86-64 guests counted.
func reportX64(s *x64.Stats) {
	if s == nil || s.Blocks == 0 && s.Untranslated == 0 {
		return
	}
	fmt.Fprintf(os.Stderr, "native: x86-64: %d blocks of %d instructions in %d bytes, %d not translated; %d entries, %d system calls, %d misses (%d filled), %d links, %d resets\n",
		s.Blocks, s.Insts, s.Bytes, s.Untranslated, s.Enters, s.Syscalls, s.Misses, s.Fills, s.Links, s.Resets)
	fmt.Fprintf(os.Stderr, "native: x86-64: interpreter exits: %d at a block's start, %d budget, %d inside a block, %d for an access (%d of them for two pages with one place in the table); %d flushes (%d full), %d finds, %d pages compared, %d loosened, %d changed, %d blocks dropped, %d unlinked; %d blocks ran after a look at a page that another CPU stored into\n",
		s.Why[0], s.Why[1], s.Why[2], s.Why[3], s.Turns, s.Flushes, s.FullFlushes, s.Finds, s.Compares, s.Loosened, s.Changed, s.Drops, s.Unlinks, s.Once)
	fmt.Fprintf(os.Stderr, "native: x86-64: %d switches to another address space, %d of them to one whose tables were kept; %d accesses into two pages, %d of them made by the engine\n", s.Switches, s.Kept, s.Straddles, s.Spans)
	fmt.Fprintf(os.Stderr, "native: x86-64: %.2f s in and around translated code, %.2f s of it making blocks\n", s.Code.Seconds(), s.Translating.Seconds())
	type step struct {
		name string
		n    uint64
	}
	var steps []step
	for name, n := range s.Steps {
		steps = append(steps, step{name, n})
	}
	sort.Slice(steps, func(i, j int) bool { return steps[i].n > steps[j].n })
	for _, st := range steps[:min(len(steps), 40)] {
		fmt.Fprintf(os.Stderr, "native: x86-64: %10d times to the interpreter for %s\n", st.n, st.name)
	}
}

func (n *native) setISA(mask uint64) uint64 {
	n.enter(0)
	mask = n.ref.SetISA(mask)
	n.fullISA = a64.Translates(mask)
	n.leave()
	if n.native != nil {
		n.native(n.fast != nil && n.fullISA)
	}
	return mask
}

func (n *native) run(cpu, regs uint64) uint64 {
	if n.timed {
		start := time.Now()
		defer func() { n.guest += time.Since(start) }()
	}
	c := n.ram[cpu:][:64]
	budget := func() uint64 { return binary.LittleEndian.Uint64(c[24:]) }
	irq := binary.LittleEndian.Uint64(c[16:])
	for {
		limit := budget()
		// The kernel's code may have left the engine at an exit to take
		// (a64.Engine.Native), with the guest's state its own until it has.
		if n.fast != nil && n.fast.Pending() || n.fast != nil && n.fullISA && limit != 0 && limit <= 1<<63-1 && (irq == 0 || binary.LittleEndian.Uint32(n.ram[irq:]) == 0) {
			steps, event := n.fast.Run(cpu, regs, false)
			if n.others != nil && n.fast.Full() {
				// Code that all the CPUs run starts again once none of
				// them does.
				n.alone(n.fast.Reset)
			}
			if event >= 0 {
				return uint64(event)
			}
			limit = steps
		}
		before := budget()
		event := n.ref.Run(cpu, regs, limit)
		n.steps += before - budget()
		if event != 0 || budget() == 0 {
			return uint64(event)
		}
	}
}

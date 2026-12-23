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

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/internal/a64"
	"github.com/adrianliechti/roomette/internal/host"
	"github.com/adrianliechti/roomette/internal/x64"
)

// userCPU runs Linux tasks for both guest architectures. The interpreters,
// translators and optional accelerator share Linux's register frames.
type userCPU struct {
	ram               []byte
	arm64             *a64.Interpreter
	arm64JIT          *a64.Engine
	amd64             *x64.CPU
	direct            *directCPU
	canTranslateARM64 bool

	// The compiled kernel can call a translator directly. ARM64 links
	// when its feature set allows translation. AMD64 links lazily once
	// the translator has run the first x86-64 program.
	linkARM64   func(on bool)
	linkAMD64   func() bool
	interpreted uint64
	timed       bool
	userTime    time.Duration
	started     time.Time

	// Multiple CPUs coordinate their translated code through the group.
	group *cpuGroup
	id    int
	// The gate protects this CPU's translators. Compiled kernel code also
	// holds it when calling a translator directly. A peer can take the
	// gate of an idle CPU to process requests on its behalf.
	gate      host.Gate
	irqOffset atomic.Uint64 // offset of the kernel's pending interrupt word
	inbox     sync.Mutex
	// +checklocks:inbox
	requests      []pageRequest
	spareRequests []pageRequest // reusable buffer owned by the gate holder

	retryBackoff  [64]writeBackoff
	storeHistory  [64]storeHistory
	writablePages [2]map[uint32]struct{} // per-translator write permissions
	// Interpreted stores record the affected pages and take a snapshot
	// when another CPU has translated code from that page.
	touched         []uint32
	before, spare4k [][]byte

	revocations, invalidations, codeChecks, kicks, exclusiveRuns uint64
}

func nativeAvailable() bool { return a64.Available() }

// cpuGroup keeps translated code coherent across the CPUs of one guest.
// Each page has four sets of CPU bits. A CPU can reuse code without a byte
// comparison while the page has no untracked writers. Each translator can
// cache write access, and interpreters mark stores until the instruction
// finishes. CPUs publish their own bits before checking for conflicts so
// at least one of two racing CPUs sees the other.
//
// A store to a page used as code normally runs through the interpreter.
// It compares the changed 64-byte chunks with the chunks containing code.
// Only a potential overlap requires other CPUs to check their blocks. If
// stores keep arriving, the writer can cache write access. Readers then
// compare blocks with RAM before executing them until write access is
// revoked. A block in progress can finish with its original instructions.
//
// A request interrupts a running peer at a block boundary. For an idle
// peer, the requesting CPU can acquire its gate and update it immediately.
type cpuGroup struct {
	base  uintptr
	ram   []byte
	cpus  atomic.Pointer[[]*userCPU]
	pages []atomic.Uint64 // per-page CPU bits
	code  []atomic.Uint64 // one bit per 64-byte chunk ever translated
	words []byte          // demand-paged backing for pages and code outside the Go heap

	// A CPU holds exclusiveMu while joining the group or running alone.
	// The compiled kernel checks exclusiveWaiters before entering user code.
	exclusiveMu      sync.Mutex
	exclusiveWaiters atomic.Int32
	// CPUs share translated code by default (ROOMETTE_NATIVE_SHARE).
	arm64Code *a64.Code
	amd64Code *x64.Code
}

// Each set occupies 16 bits, one per CPU.
const (
	cachedCodeBits       = 0  // can run cached blocks without comparing with RAM
	arm64WriteBits       = 16 // translated ARM64 code can write without notification
	amd64WriteBits       = 32 // translated AMD64 code can write without notification
	interpreterWriteBits = 48 // an interpreter is writing to the page
)

// Index into userCPU.writablePages.
const (
	openARM64 = iota
	openAMD64
)

// IPI_KICK leaves translated code so the CPU can service its inbox.
const kick = 1 << 27

// A pageRequest asks a peer to update its translations for one page.
type pageRequest struct {
	page uint32
	kind uint8
}

const (
	revalidateCode   = iota // check the page before reusing its blocks
	revokeWrites            // drop cached write permissions
	checkCodeChanges        // revalidate only if translated bytes changed
)

// Limit how long a writer defers stores to the interpreter for readers.
const (
	maxCodeChecks        = 256
	maxInterpretedStores = 1024
)

func newCPUGroup(ram []byte) (*cpuGroup, error) {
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
	s := &cpuGroup{
		base:  uintptr(unsafe.Pointer(&ram[0])),
		ram:   ram,
		words: words,
		pages: unsafe.Slice(word(0), pages),
		code:  unsafe.Slice(word(pages), pages),
	}
	s.cpus.Store(&[]*userCPU{})
	return s, nil
}

// close releases the shared page metadata after all CPUs have stopped.
func (s *cpuGroup) close() { host.Release(s.words) }

func (s *cpuGroup) index(page []byte) uint32 {
	return uint32((uintptr(unsafe.Pointer(&page[0])) - s.base) >> 12)
}

func (s *cpuGroup) page(i uint32) []byte { return s.ram[uint64(i)<<12:][:1<<12] }

// join installs the callbacks that keep this CPU in sync with its peers.
func (s *cpuGroup) join(n *userCPU) {
	if n.arm64JIT == nil {
		return // interpreter-only CPUs take turns
	}
	s.exclusiveMu.Lock()
	defer s.exclusiveMu.Unlock()
	cpus := *s.cpus.Load()
	n.group, n.id = s, len(cpus)
	n.gate.Alone = &s.exclusiveWaiters
	n.arm64JIT.SetGate(&n.gate)
	n.amd64.SetGate(&n.gate)
	n.arm64JIT.Watch(func(page []byte) bool {
		n.amd64.Shut(page)
		return n.canReuseCode(page, amd64WriteBits)
	}, n.notifyCodeChange, func() { n.clearWrites(openARM64, arm64WriteBits) })
	n.amd64.Watch(func(page []byte) bool {
		n.arm64JIT.Stored(page)
		return n.interceptStore(page, openAMD64, amd64WriteBits)
	}, func(page []byte) bool {
		n.arm64JIT.Shut(page)
		return n.canReuseCode(page, arm64WriteBits)
	}, func() { n.clearWrites(openAMD64, amd64WriteBits) }, n.finishStores)
	// The interpreters share memory. Stores already notify the ARM64
	// translator, so also notify AMD64 and track writes for peers.
	n.arm64.SetForeign(func(page []byte) bool {
		n.amd64.Stored(page)
		n.beforeStore(page)
		return false
	})
	n.arm64.Settled(n.finishStores)
	n.arm64JIT.SetForeign(func(page []byte) bool {
		return n.amd64.Stored(page) || n.interceptStore(page, openARM64, arm64WriteBits)
	})
	n.arm64JIT.Covers(n.markCode)
	n.amd64.Covers(n.markCode)
	// A shared branch can skip the next block's validity check. Prevent
	// linking while another CPU may write to that page.
	hasPeerWriter := func(page []byte) bool {
		word := s.pages[s.index(page)].Load()
		return n.peerMask(word, arm64WriteBits)|n.peerMask(word, amd64WriteBits)|n.peerMask(word, interpreterWriteBits) != 0
	}
	n.arm64JIT.Linkable(hasPeerWriter)
	n.amd64.Linkable(hasPeerWriter)
	n.arm64.Space().OnAlone(n.runExclusive)
	cpus = append(slices.Clone(cpus), n)
	s.cpus.Store(&cpus)
}

// enter acquires the CPU gate and handles pending requests before running
// a task or calling a translator from Linux. A zero offset denotes a call
// without a task. The matching leave releases the gate.
//
// +checklocksignore
func (n *userCPU) enter(cpu uint64) {
	s := n.group
	if s == nil {
		return
	}
	if cpu != 0 && n.irqOffset.Load() == 0 {
		n.irqOffset.Store(n.irqWord(cpu))
	}
	// Give pending exclusive operations a chance to acquire all gates.
	if s.exclusiveWaiters.Load() != 0 {
		s.exclusiveMu.Lock()
		s.exclusiveMu.Unlock()
	}
	n.gate.Lock()
	n.drainRequests()
}

// leave ends what enter began.
func (n *userCPU) leave() {
	if n.group == nil {
		return
	}
	n.finishStores()
	n.release()
}

// release handles requests queued just before unlocking. If another CPU
// wins the gate, it takes responsibility for those requests.
//
// +checklocksignore
func (n *userCPU) release() {
	for {
		n.gate.Unlock()
		if !n.gate.Asked.Load() || !n.gate.TryLock() {
			return
		}
		n.drainRequests()
	}
}

// drainRequests processes the inbox while the caller holds the CPU gate.
func (n *userCPU) drainRequests() {
	for n.gate.Asked.Load() {
		n.inbox.Lock()
		requests := n.requests
		n.requests = n.spareRequests[:0]
		n.gate.Asked.Store(false)
		n.inbox.Unlock()
		for _, request := range requests {
			n.applyRequest(request)
		}
		n.spareRequests = requests[:0]
	}
}

// applyRequest updates both translators before clearing this CPU's bits.
func (n *userCPU) applyRequest(request pageRequest) {
	s := n.group
	page, word := s.page(request.page), &s.pages[request.page]
	switch request.kind {
	case revokeWrites:
		n.arm64JIT.Shut(page)
		n.amd64.Shut(page)
		word.And(^(1<<(arm64WriteBits+n.id) | 1<<(amd64WriteBits+n.id)))
	case checkCodeChanges:
		// Both translators must finish checking before we clear the bit.
		if arm64, amd64 := n.arm64JIT.Changed(page), n.amd64.Changed(page); arm64 || amd64 {
			break
		}
		fallthrough
	case revalidateCode:
		n.arm64JIT.Stored(page)
		n.amd64.Stored(page)
		word.And(^(1 << (cachedCodeBits + n.id)))
	}
}

// requestPeers applies the request to idle CPUs and queues it for running
// CPUs. It returns true if every target completed the request immediately.
func (n *userCPU) requestPeers(targets uint64, page uint32, kind uint8) bool {
	request := pageRequest{page: page, kind: kind}
	done := true
	for _, peer := range *n.group.cpus.Load() {
		if peer == n || targets&(1<<peer.id) == 0 {
			continue
		}
		if peer.gate.TryLock() {
			// An idle CPU can defer the comparison until it next runs.
			immediate := request
			if immediate.kind == checkCodeChanges {
				immediate.kind = revalidateCode
			}
			peer.applyRequest(immediate)
			peer.drainRequests()
			peer.release()
			continue
		}
		peer.inbox.Lock()
		if last := len(peer.requests) - 1; last < 0 || peer.requests[last] != request {
			peer.requests = append(peer.requests, request)
		}
		peer.gate.Asked.Store(true)
		peer.inbox.Unlock()
		// Close the race with a peer releasing its gate. If the peer
		// is still running, interrupt it at the next block boundary.
		if peer.gate.TryLock() {
			peer.drainRequests()
			peer.release()
			continue
		}
		peer.kick()
		n.kicks++
		done = false
	}
	return done
}

// kick requests a prompt return from translated code.
func (n *userCPU) kick() {
	if word := n.irqOffset.Load(); word != 0 && word%4 == 0 && word <= uint64(len(n.ram))-4 {
		if at := (*uint32)(unsafe.Pointer(&n.ram[word])); atomic.LoadUint32(at)&kick == 0 {
			atomic.OrUint32(at, kick)
		}
	}
}

// peerMask extracts a set of CPUs, excluding this one.
func (n *userCPU) peerMask(word uint64, kind int) uint64 {
	return word >> kind & (1<<MaxCPUs - 1) &^ (1 << n.id)
}

// interceptStore returns true to interpret a store to a code page.
// Otherwise it records cached write access and tells readers to revalidate.
func (n *userCPU) interceptStore(page []byte, list, kind int) bool {
	s := n.group
	i := s.index(page)
	word, mine := &s.pages[i], uint64(1)<<(kind+n.id)
	old := word.Load()
	if old&mine != 0 {
		return false // write access is already recorded
	}
	if n.peerMask(old, cachedCodeBits) != 0 && n.shouldInterpretStore(i) {
		return true
	}
	if n.writablePages[list] == nil {
		n.writablePages[list] = map[uint32]struct{}{}
	}
	n.writablePages[list][i] = struct{}{}
	old = word.Or(mine)
	if s.code[i].Load() != 0 {
		// Translators publish code coverage before checking for writers.
		// Check coverage after publishing write access, then unlink any
		// branches that could bypass a comparison.
		n.arm64JIT.Opened(page)
		n.amd64.Opened(page)
	}
	if readers := n.peerMask(old, cachedCodeBits); readers != 0 {
		n.invalidations++
		n.requestPeers(readers, i, revalidateCode)
	}
	return false
}

// storeHistory tracks recent interpreted stores and their effect on peers.
type storeHistory struct {
	page   uint32
	stores uint16
	checks uint16
	last   time.Duration // time since this CPU started
}

// shouldInterpretStore allows transient writes to leave cached code intact.
// Sustained writes switch to cached write access and code revalidation.
func (n *userCPU) shouldInterpretStore(page uint32) bool {
	history := &n.storeHistory[page%uint32(len(n.storeHistory))]
	now := time.Since(n.started)
	if history.page != page || now-history.last > time.Millisecond {
		*history = storeHistory{page: page}
	}
	history.last = now
	if history.stores == maxInterpretedStores || history.checks >= maxCodeChecks {
		*history = storeHistory{page: page}
		return false
	}
	history.stores++
	return true
}

// canReuseCode claims a page for execution without repeated byte checks.
// A conflicting writer can revoke its cached write access and let us retry.
func (n *userCPU) canReuseCode(page []byte, otherWriteBits int) bool {
	s := n.group
	i := s.index(page)
	word, mine := &s.pages[i], uint64(1)<<(cachedCodeBits+n.id)
	if own := uint64(1) << (otherWriteBits + n.id); word.Load()&own != 0 {
		word.And(^own)
	}
	for retried := false; ; retried = true {
		// Avoid contended atomic writes if another CPU is already writing.
		old := word.Load()
		writers := n.peerMask(old, arm64WriteBits) | n.peerMask(old, amd64WriteBits)
		if writers|n.peerMask(old, interpreterWriteBits) == 0 {
			old = word.Or(mine)
			writers = n.peerMask(old, arm64WriteBits) | n.peerMask(old, amd64WriteBits)
			if writers|n.peerMask(old, interpreterWriteBits) == 0 {
				return true
			}
			// Preserve a bit held by this CPU's other translator.
			if old&mine == 0 {
				word.And(^mine)
			}
		}
		// Interpreters clear their own bits at the end of an instruction.
		// Ask translated writers to revoke write access at most once here.
		if writers == 0 || retried || !n.shouldRevokeWrites(i) {
			return false
		}
		n.revocations++
		if !n.requestPeers(writers, i, revokeWrites) {
			return false
		}
	}
}

// writeBackoff limits revocation requests for frequently written pages.
type writeBackoff struct {
	page     uint32
	attempts uint8
	skip     uint32 // remaining checks before the next request
	last     time.Duration
}

// shouldRevokeWrites backs off exponentially while a page stays busy.
func (n *userCPU) shouldRevokeWrites(page uint32) bool {
	backoff := &n.retryBackoff[page%uint32(len(n.retryBackoff))]
	if backoff.page == page && backoff.skip > 0 {
		backoff.skip--
		return false
	}
	now := time.Since(n.started)
	if backoff.page != page || now-backoff.last > time.Millisecond {
		*backoff = writeBackoff{page: page}
	}
	backoff.last = now
	if backoff.attempts < 10 {
		backoff.attempts++
	}
	backoff.skip = 1<<backoff.attempts - 2
	return true
}

// markCode records which chunks of a page contain translated instructions.
func (n *userCPU) markCode(page []byte, from, to int) {
	s := n.group
	if mask := chunkMask(from, to); s.code[s.index(page)].Load()&mask != mask {
		s.code[s.index(page)].Or(mask)
	}
}

// chunkMask selects the 64-byte chunks intersecting [from, to).
func chunkMask(from, to int) uint64 {
	if to <= from {
		return 0
	}
	return ^uint64(0) << (from >> 6) & (^uint64(0) >> (63 - (to-1)>>6))
}

// notifyCodeChange handles a guest instruction-cache invalidation.
func (n *userCPU) notifyCodeChange(page []byte, off uint64) {
	s := n.group
	n.amd64.Stored(page)
	i := s.index(page)
	if readers := n.peerMask(s.pages[i].Load(), cachedCodeBits); readers != 0 && s.code[i].Load()&(1<<(off>>6)) != 0 {
		n.codeChecks++
		n.requestPeers(readers, i, checkCodeChanges)
	}
}

// clearWrites drops the write bits for one translator's cached pages.
func (n *userCPU) clearWrites(list, kind int) {
	s := n.group
	mine := ^(uint64(1) << (kind + n.id))
	for i := range n.writablePages[list] {
		s.pages[i].And(mine)
	}
	clear(n.writablePages[list])
}

// beforeStore publishes an interpreter write and snapshots shared code.
func (n *userCPU) beforeStore(page []byte) {
	s := n.group
	i := s.index(page)
	word, mine := &s.pages[i], uint64(1)<<(interpreterWriteBits+n.id)
	if word.Load()&mine != 0 {
		return
	}
	var before []byte
	if n.peerMask(word.Or(mine), cachedCodeBits) != 0 {
		if last := len(n.spare4k) - 1; last >= 0 {
			before, n.spare4k = n.spare4k[last], n.spare4k[:last]
		} else {
			before = make([]byte, 1<<12)
		}
		copy(before, page)
	}
	n.touched, n.before = append(n.touched, i), append(n.before, before)
}

// finishStores clears interpreter write bits after an instruction and
// asks peers to check blocks that might overlap the changed bytes.
func (n *userCPU) finishStores() {
	if len(n.touched) == 0 {
		return
	}
	s := n.group
	mine := uint64(1) << (interpreterWriteBits + n.id)
	for k, i := range n.touched {
		before := n.before[k]
		readers := n.peerMask(s.pages[i].And(^mine), cachedCodeBits)
		if readers != 0 && (before == nil || s.code[i].Load()&changedChunks(before, s.page(i)) != 0) {
			n.codeChecks++
			if history := &n.storeHistory[i%uint32(len(n.storeHistory))]; history.page == i {
				history.checks++
			}
			n.requestPeers(readers, i, checkCodeChanges)
		}
		if before != nil {
			n.spare4k = append(n.spare4k, before)
		}
	}
	n.touched, n.before = n.touched[:0], n.before[:0]
}

// changedChunks returns a bit for every 64-byte chunk that changed.
func changedChunks(a, b []byte) (mask uint64) {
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

// runExclusive holds all CPU gates while running f, for example to
// emulate an atomic access the host cannot perform in one instruction.
func (n *userCPU) runExclusive(f func()) {
	s := n.group
	n.release()
	n.exclusiveRuns++
	s.exclusiveWaiters.Add(1)
	s.exclusiveMu.Lock()
	cpus := *s.cpus.Load()
	for _, peer := range cpus {
		if !peer.gate.TryLock() {
			peer.kick()
			peer.gate.Lock()
		}
	}
	n.drainRequests()
	f()
	s.exclusiveWaiters.Add(-1)
	for _, peer := range cpus {
		if peer != n {
			peer.release()
		}
	}
	s.exclusiveMu.Unlock()
}

// newUserCPU sets up the interpreters and translators.
func newUserCPU(ram []byte, clock func() uint64, group *cpuGroup, direct bool) (*userCPU, error) {
	n := &userCPU{
		ram:               ram,
		canTranslateARM64: true,
		timed:             os.Getenv("ROOMETTE_NATIVE_STATS") != "",
		started:           time.Now(),
	}
	if os.Getenv("ROOMETTE_NATIVE") != "0" && nativeAvailable() {
		size := a64.CodeSize
		if mib, err := strconv.Atoi(os.Getenv("ROOMETTE_NATIVE_CODE")); err == nil {
			size = mib << 20
		}
		var err error
		if group == nil || !shareCode() {
			n.arm64JIT, err = a64.New(ram, size)
		} else {
			if group.arm64Code == nil {
				group.arm64Code, err = a64.NewCode(size, true)
			}
			if err == nil {
				n.arm64JIT = a64.NewWith(ram, group.arm64Code)
			}
		}
		if err != nil {
			return nil, err
		}
		n.arm64JIT.Timed = n.timed
		if n.timed {
			n.arm64JIT.Stats.Steps = map[uint32]uint64{}
		}
		if os.Getenv("ROOMETTE_NATIVE_STATS") == "2" {
			n.arm64JIT.Stats.StepWords = map[uint32]uint64{}
		}
	}
	n.arm64 = a64.NewInterpreter(ram, n.arm64JIT)
	n.amd64 = x64.New(ram, n.arm64.Space())
	if n.arm64JIT != nil && group != nil && shareCode() {
		if group.amd64Code == nil {
			group.amd64Code = x64.NewCode(true)
		}
		n.amd64.ShareCode(group.amd64Code)
	}
	n.amd64.EndEarly()
	n.arm64.SetClock(clock)
	n.amd64.SetClock(clock)
	if direct {
		n.enableDirect()
	}
	if n.arm64JIT != nil {
		n.amd64.EnableNative()
		n.amd64.Timed(n.timed, os.Getenv("ROOMETTE_NATIVE_STATS") == "2")
		// Each translator tracks writes to pages containing the other's
		// code. ARM64 delegates conflicting writes to the interpreter.
		// AMD64 notifies ARM64 before writing and revokes write access
		// when ARM64 wants to reuse the page as code.
		n.arm64.SetForeign(n.amd64.Stored)
		var said func([]byte, uint64)
		if direct {
			said = func([]byte, uint64) { n.direct.newCode = true }
		}
		n.arm64JIT.Watch(func(page []byte) bool {
			n.amd64.Shut(page)
			return true
		}, said, nil)
		n.amd64.Watch(func(page []byte) bool {
			n.arm64JIT.Stored(page)
			return false
		}, nil, nil, nil)
	}
	return n, nil
}

// shareCode enables one translation cache per architecture for the VM.
func shareCode() bool { return os.Getenv("ROOMETTE_NATIVE_SHARE") != "0" }

// trim releases an idle CPU's cached address translations.
func (n *userCPU) trim() {
	if n.arm64JIT != nil {
		n.arm64JIT.Trim()
	}
	n.amd64.Trim()
}

func (n *userCPU) close() {
	if n.timed {
		reportX64(n.amd64.Translated())
	}
	n.amd64.Close()
	if n.arm64JIT != nil {
		if n.timed {
			reportNative(n.arm64JIT)
		}
		n.arm64JIT.Close()
	}
	if n.timed {
		if n.amd64.NativeInstructions != 0 {
			fmt.Fprintf(os.Stderr, "native: %d x86-64 instructions in translated blocks\n", n.amd64.NativeInstructions)
		}
		fmt.Fprintf(os.Stderr, "native: %d interpreted instructions, %.2f s in guest execution, %.2f s in kernel and host\n", n.interpreted, n.userTime.Seconds(), (time.Since(n.started) - n.userTime).Seconds())
		if n.group != nil {
			fmt.Fprintf(os.Stderr, "native: CPU %d requested %d write revocations, %d code invalidations and %d code checks, sent %d interrupts and ran %d exclusive operations\n",
				n.id, n.revocations, n.invalidations, n.codeChecks, n.kicks, n.exclusiveRuns)
		}
	}
}

// Linux identifies the active address space in the first two words of kw_cpu.
func (n *userCPU) addressSpace(cpu uint64) accel.AddressSpace {
	state := n.ram[cpu:][:16]
	return accel.AddressSpace{
		PhysicalBase:  binary.LittleEndian.Uint64(state),
		PageTableRoot: binary.LittleEndian.Uint64(state[8:]),
	}
}

func (n *userCPU) runAMD64(cpu, regs uint64) uint64 {
	ev := n.executeAMD64(cpu, regs)
	if n.linkAMD64 != nil && n.linkAMD64() {
		n.linkAMD64 = nil
	}
	if s := n.group; s != nil && s.amd64Code != nil && s.amd64Code.Full() {
		// A shared code cache can only be reset while all CPUs are stopped.
		n.runExclusive(s.amd64Code.Reset)
	}
	return ev
}

func (n *userCPU) executeAMD64(cpu, regs uint64) uint64 {
	if !n.timed {
		return n.amd64.Run(cpu, regs)
	}
	start := time.Now()
	budgetBytes := n.ram[cpu+a64.CPUBudget:]
	budget := binary.LittleEndian.Uint64(budgetBytes)
	before := n.amd64.NativeInstructions
	ev := n.amd64.Run(cpu, regs)
	n.interpreted += budget - binary.LittleEndian.Uint64(budgetBytes) - (n.amd64.NativeInstructions - before)
	n.userTime += time.Since(start)
	return ev
}

// irqWord returns the offset of the pending interrupt word, or zero.
func (n *userCPU) irqWord(cpu uint64) uint64 {
	return binary.LittleEndian.Uint64(n.ram[cpu+16:])
}

// pending checks for an interrupt before entering guest code.
func (n *userCPU) pending(word uint64) bool {
	return word != 0 && atomic.LoadUint32((*uint32)(unsafe.Pointer(&n.ram[word:][:4][0]))) != 0
}

// shortBudget is more than the instructions of any translated block. A budget
// that does not cover the next block ends early instead of having the
// interpreter run what is left of it: Linux starts another slice after it all
// the same. Only a budget of one is exact, which steps a traced task.
const shortBudget = 65

// endSlice reports that the budget is used up.
func (n *userCPU) endSlice(cpu uint64) uint64 {
	state := n.ram[cpu:][:64]
	binary.LittleEndian.PutUint64(state[a64.CPUBudget:], 0)
	clear(state[a64.CPUEvent:][:24])
	return a64.EvBudget
}

const interrupt = 6 // KW_EV_INTERRUPT in kw_emu.h

// interrupted updates the Linux event record without retiring an instruction.
func (n *userCPU) interrupted(cpu uint64) uint64 {
	event := n.ram[cpu+a64.CPUEvent:][:24]
	clear(event)
	binary.LittleEndian.PutUint32(event, interrupt)
	return interrupt
}

// consumeKick clears a translator interrupt only when no other interrupt
// needs to be reported to Linux.
func (n *userCPU) consumeKick(cpu, event uint64) bool {
	if event != interrupt || n.group == nil {
		return false
	}
	word := n.irqWord(cpu)
	return word != 0 && word%4 == 0 && word <= uint64(len(n.ram))-4 &&
		atomic.CompareAndSwapUint32((*uint32)(unsafe.Pointer(&n.ram[word])), kick, 0)
}

// flush invalidates every execution path, including ones that are idle.
// Linux passes (0, 0) for all page tables and (0, ^uint64(0)) for one.
func (n *userCPU) flush(cpu, start, end uint64) error {
	n.enter(0)
	space := n.addressSpace(cpu)
	n.arm64.FlushSpace(space.PageTableRoot, start, end)
	n.amd64.FlushSpace(space.PhysicalBase, space.PageTableRoot, start, end)
	n.leave()
	if n.direct == nil {
		return nil
	}
	return n.direct.vcpu.Flush(accel.Invalidation{
		Space: space, Start: start, End: end, AllSpaces: start == 0 && end == 0,
	})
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

func (n *userCPU) setARM64ISA(mask uint64) uint64 {
	n.enter(0)
	if n.direct != nil {
		n.direct.unlink() // the next links go by the new features
		if !hostIsAMD64 {
			mask &= n.direct.supportedFeatures
		}
	}
	mask = n.arm64.SetISA(mask)
	n.canTranslateARM64 = a64.Translates(mask)
	n.leave()
	if n.linkARM64 != nil {
		n.linkARM64(n.arm64JIT != nil && n.canTranslateARM64)
	}
	return mask
}

func (n *userCPU) runARM64(cpu, regs uint64) uint64 {
	if n.timed {
		start := time.Now()
		defer func() { n.userTime += time.Since(start) }()
	}
	c := n.ram[cpu:][:64]
	budget := func() uint64 { return binary.LittleEndian.Uint64(c[a64.CPUBudget:]) }
	irq := binary.LittleEndian.Uint64(c[16:])
	for {
		limit := budget()
		// Finish any pending exit from the compiled kernel before checking
		// the budget and interrupts for a fresh block.
		if n.arm64JIT != nil && (n.arm64JIT.Pending() || n.canTranslateARM64 && limit != 0 &&
			limit <= 1<<63-1 && (irq == 0 || binary.LittleEndian.Uint32(n.ram[irq:]) == 0)) {
			steps, event := n.arm64JIT.Run(cpu, regs, false)
			if n.group != nil && n.arm64JIT.Full() {
				// Stop all CPUs before resetting a shared code cache.
				n.runExclusive(n.arm64JIT.Reset)
			}
			if event >= 0 {
				return uint64(event)
			}
			limit = steps
			if left := budget(); limit == left && left > 1 && left < shortBudget {
				return n.endSlice(cpu)
			}
		}
		before := budget()
		event := n.arm64.Run(cpu, regs, limit)
		n.interpreted += before - budget()
		if event != 0 || budget() == 0 {
			return uint64(event)
		}
	}
}

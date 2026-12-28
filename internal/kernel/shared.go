//go:build arm64 || amd64

package kernel

import (
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

// What the instances of a module on one shared memory have in common, and
// what each has for the instructions that the runtime answers itself.

// waiters are those who wait for a notification at an address of a memory,
// in the order they came.
type waiters struct {
	sync.Mutex
	at map[uint64][]*waiter
	// procs is how many goroutines the host runs at once (GOMAXPROCS), and
	// c counts the instances that may take one of them, and those that
	// sleep. A waiter looks for its notification before it sleeps (Look)
	// only while, with it, no more are awake than procs: where it would
	// take a processor from nobody.
	procs int32
	c     *counts
	own   counts
	n     atomic.Int32 // the instances of the memory that c counts
	// all is every waiter, which the end of the instances' goroutines
	// (Options.Done) wakes once it has come.
	all   []*waiter
	ended atomic.Bool
}

// counts are of instances that run on goroutines of their own, as a guest's
// CPUs do: how many there are, and how many of them sleep. Those of every
// memory whose instances end (Options.Done), as every guest's do, count
// among the process's, so that a host that runs several guests looks and
// sleeps as their CPUs together make it best to. Those of another count
// among their memory's own.
type counts struct{ instances, sleeping atomic.Int32 }

var process counts

func (c *counts) awake() int32 { return c.instances.Load() - c.sleeping.Load() }

func (w *waiters) mayLook() bool { return w.c.awake() <= w.procs }

// A waiter's goroutine says when it sleeps. It is awake again when it says
// so, or as soon as a notification is on its way to it (notify): the host
// may take a while to run it, the longer the fewer processors are free, and
// a CPU that looks meanwhile is to see that another needs one.
func (w *waiters) sleeps(x *waiter) {
	x.asleep.Store(true)
	w.c.sleeping.Add(1)
}

func (w *waiters) wakes(x *waiter) {
	if x.asleep.Swap(false) {
		w.c.sleeping.Add(-1)
	}
}

// join counts another instance of the memory, which runs.
func (w *waiters) join() {
	w.n.Add(1)
	w.c.instances.Add(1)
}

// A waiter is one instance, or the host for it, while it waits. Its
// channel holds at most the one notification that took it out of the
// line. Where the system has futexes (hasFutex), and the host runs as many
// goroutines at once as there are waiters, a wait of the instance's sleeps
// in one at notified instead, which the notification sets and wakes: the
// thread that waits is the one that the system wakes, where a channel's
// receiver waits for the Go scheduler to find it a thread, and for that
// thread to wake. With more waiters than that, the threads that wake from
// futexes would each wait for a turn of the host's processors besides,
// which a channel's receiver gets from the scheduler as it wakes.
type waiter struct {
	wake        chan struct{}
	notified    uint32      // atomic
	futex       bool        // the wait sleeps at notified
	asleep      atomic.Bool // counted among those that sleep
	timer, idle *time.Timer
	look        Look
}

func (w *waiters) newWaiter() *waiter {
	x := &waiter{wake: make(chan struct{}, 1)}
	w.Lock()
	w.all = append(w.all, x)
	w.Unlock()
	return x
}

// woken says whether a notification took the waiter out of the line.
func (x *waiter) woken() bool {
	if x.futex {
		return atomic.LoadUint32(&x.notified) != 0
	}
	return len(x.wake) != 0
}

// end counts the instances no longer once done is closed, and wakes every
// waiter that sleeps in a futex, which sees that the instances end. One
// that was about to sleep then misses the wake: it sleeps a second at
// most, and then sees it.
func (w *waiters) end(done <-chan struct{}) {
	<-done
	w.ended.Store(true)
	w.c.instances.Add(-w.n.Load())
	if !hasFutex {
		return
	}
	w.Lock()
	all := w.all
	w.Unlock()
	for _, x := range all {
		futexWake(&x.notified, 1<<31-1)
	}
}

func (w *waiters) add(at uint64, x *waiter) {
	if w.at == nil {
		w.at = map[uint64][]*waiter{}
	}
	w.at[at] = append(w.at[at], x)
}

// leave takes x out of the line at an address, and the notification from
// its channel if one took it out before.
func (w *waiters) leave(at uint64, x *waiter) (waiting bool) {
	w.Lock()
	defer w.Unlock()
	line := w.at[at]
	for i, other := range line {
		if other == x {
			if len(line) == 1 {
				delete(w.at, at)
			} else {
				w.at[at] = append(line[:i:i], line[i+1:]...)
			}
			return true
		}
	}
	if !x.futex {
		select {
		case <-x.wake:
		default:
		}
	}
	return false
}

// notify takes up to count waiters out of the line at an address and wakes
// them.
func (w *waiters) notify(at uint64, count uint32) uint32 {
	var buf [8]*waiter
	sleeping := buf[:0]
	w.Lock()
	line := w.at[at]
	n := int(min(uint64(count), uint64(len(line))))
	for _, x := range line[:n] {
		w.wakes(x)
		if x.futex {
			atomic.StoreUint32(&x.notified, 1)
			sleeping = append(sleeping, x)
		} else {
			x.wake <- struct{}{}
		}
	}
	if n == len(line) {
		delete(w.at, at)
	} else {
		w.at[at] = line[n:]
	}
	w.Unlock()
	for _, x := range sleeping {
		futexWake(&x.notified, 1)
	}
	return uint32(n)
}

// What memory.atomic.wait returns.
const (
	waitWoken = iota
	waitOther // the memory had another value
	waitTimeout
)

// wait is memory.atomic.wait: until a notification at the address, or for
// so many nanoseconds if they are not negative, and only if the memory has
// the expected value there.
func (inst *Instance) wait(at uint64, width int, expected uint64, timeout int64) uint32 {
	w := inst.waiters
	p := unsafe.Pointer(&inst.mem[at])
	w.Lock()
	var value uint64
	if width == 4 {
		value, expected = uint64(atomic.LoadUint32((*uint32)(p))), uint64(uint32(expected))
	} else {
		value = atomic.LoadUint64((*uint64)(p))
	}
	if value != expected {
		w.Unlock()
		return waitOther
	}
	if timeout == 0 {
		w.Unlock()
		return waitTimeout
	}
	self := inst.waiter
	self.futex = hasFutex && w.c.instances.Load() <= w.procs
	atomic.StoreUint32(&self.notified, 0)
	w.add(at, self)
	w.Unlock()
	left := time.Duration(timeout)
	var start time.Time
	look := w.mayLook()
	if look {
		// Not past the wait's own time, which then has passed.
		start = time.Now()
		look := self.look.For()
		if timeout > 0 {
			look = min(look, left)
		}
		// And no longer than the host has the processor to spare: another
		// CPU that wakes meanwhile may need it.
		for !self.woken() && time.Since(start) < look && w.mayLook() {
		}
		left -= time.Since(start)
	}
	if self.futex {
		found := inst.sleep(at, timeout < 0, left)
		if look {
			self.look.Waited(time.Since(start), found)
		}
		if !found {
			return waitTimeout
		}
		return waitWoken
	}
	var late <-chan time.Time
	if timeout > 0 {
		if self.timer == nil {
			self.timer = time.NewTimer(left)
		} else {
			self.timer.Reset(left)
		}
		late = self.timer.C
	}
	var idle <-chan time.Time
	if inst.idle != nil && !self.woken() {
		inst.idle()
		if timeout < 0 || left > inst.idleAfter {
			if self.idle == nil {
				self.idle = time.NewTimer(inst.idleAfter)
			} else {
				self.idle.Reset(inst.idleAfter)
			}
			idle = self.idle.C
		}
	}
	found := true
	w.sleeps(self)
	defer w.wakes(self)
	for {
		select {
		case <-self.wake:
			if late != nil {
				self.timer.Stop()
			}
		case <-late:
			found = !w.leave(at, self)
		case <-idle:
			w.wakes(self)
			inst.idle()
			w.sleeps(self)
			self.idle.Reset(inst.idleAfter)
			continue
		case <-inst.done:
			w.leave(at, self)
			runtime.Goexit()
		}
		break
	}
	if idle != nil {
		self.idle.Stop()
	}
	if look {
		self.look.Waited(time.Since(start), found)
	}
	if !found {
		return waitTimeout
	}
	return waitWoken
}

// sleep is where a wait sleeps in a futex, for at most left unless it waits
// for ever: it says whether a notification ended it.
func (inst *Instance) sleep(at uint64, ever bool, left time.Duration) bool {
	w, self := inst.waiters, inst.waiter
	now := time.Now()
	deadline := now.Add(left)
	var idle time.Time
	if inst.idle != nil {
		inst.idle()
		idle = now.Add(inst.idleAfter)
	}
	for !self.woken() {
		if w.ended.Load() {
			w.leave(at, self)
			runtime.Goexit()
		}
		// A second at most at a time: what end may miss.
		d := time.Second
		if !ever {
			if d = min(d, time.Until(deadline)); d <= 0 {
				return !w.leave(at, self)
			}
		}
		if !idle.IsZero() {
			if until := time.Until(idle); until > 0 {
				d = min(d, until)
			} else {
				inst.idle()
				idle = time.Now().Add(inst.idleAfter)
				continue
			}
		}
		w.sleeps(self)
		futexWait(&self.notified, 0, d)
		w.wakes(self)
	}
	return true
}

// WhenIdle has f run on the instance's goroutine whenever a wait of the
// instance (memory.atomic.wait, or Sleep) is about to sleep, and again each
// time it has slept for d more without a notification, while the wait goes
// on: for what a CPU that is idle may give back. f returns at once unless
// it gives something back, and a notification while it runs ends the wait
// once it returns.
func (inst *Instance) WhenIdle(d time.Duration, f func()) { inst.idle, inst.idleAfter = f, d }

// Asleep runs f, in which the instance's goroutine sleeps for the host
// (in an idle loop of its own, say): meanwhile the instance counts as one
// that sleeps, as it does in a wait.
func (inst *Instance) Asleep(f func()) {
	inst.waiters.sleeps(inst.waiter)
	defer inst.waiters.wakes(inst.waiter)
	f()
}

// Sleep has the host wait as memory.atomic.wait does at a 32-bit word,
// while it holds expected, for at most d (none if it is negative), with a
// look first as the instance's own waits have: it says whether a
// notification ended the wait, or the word held another value.
func (inst *Instance) Sleep(at uint64, expected uint32, d time.Duration) bool {
	// Not for ever, as a negative timeout of memory.atomic.wait is.
	return inst.wait(at, 4, uint64(expected), int64(max(d, 0))) != waitTimeout
}

// Listen has the host wait as memory.atomic.wait does, for whatever else
// it waits for besides: the channel gets the notification that wakes it.
// The host says with Unlisten that it waits no longer, notified or not. One
// goroutine at a time listens for an instance: the one that runs it.
func (inst *Instance) Listen(at uint64) <-chan struct{} {
	inst.waiters.Lock()
	inst.waiter.futex = false
	inst.waiters.add(at, inst.waiter)
	inst.waiters.Unlock()
	return inst.waiter.wake
}

func (inst *Instance) Unlisten(at uint64) { inst.waiters.leave(at, inst.waiter) }

// Notify is memory.atomic.notify from the host: it wakes up to count of
// those who wait at the address, and returns how many.
func (inst *Instance) Notify(at uint64, count uint32) uint32 {
	return inst.waiters.notify(at, count)
}

// address is where an access of width bytes is that the code names with an
// address and an offset, as the code's own accesses take those; it must be
// aligned and in the memory.
func (inst *Instance) address(a, off uint64, width int) (uint64, bool) {
	a = a&inst.ctx[ctxMemMask] + off
	return a, a%uint64(width) == 0 && a <= uint64(len(inst.mem)) && uint64(width) <= uint64(len(inst.mem))-a
}

// own runs one of the runtime's functions for the code, with the arguments
// and the result where an import has them. It returns a trap if the code
// cannot go on.
func (inst *Instance) own(which int, a []uint64) int {
	m := inst.Module
	wide := m.Mems[0].Is64
	arg := func(i int) uint64 {
		if i == 0 && wide {
			return a[0]
		}
		return uint64(uint32(a[i]))
	}
	switch which {
	case ownNotify:
		at, ok := inst.address(a[0], a[2], 4)
		if !ok {
			return trapAtomic
		}
		a[0] = uint64(inst.waiters.notify(at, uint32(a[1])))
	case ownWait32, ownWait64:
		width := 4 << (which - ownWait32)
		at, ok := inst.address(a[0], a[3], width)
		if !ok {
			return trapAtomic
		}
		a[0] = uint64(inst.wait(at, width, a[1], int64(a[2])))
	case ownInit:
		to, from, n, segment := arg(0), arg(1), arg(2), int(uint32(a[3]))
		var data []byte
		if segment >= len(m.Datas) {
			return trapMemory
		}
		if !inst.dropped[segment] {
			data = m.Datas[segment].Bytes
		}
		if from+n > uint64(len(data)) || to > uint64(len(inst.mem)) || n > uint64(len(inst.mem))-to {
			return trapMemory
		}
		copy(inst.mem[to:], data[from:from+n])
	case ownDrop:
		if segment := int(uint32(a[0])); segment < len(inst.dropped) {
			inst.dropped[segment] = true
		}
	}
	return -1
}

// Clone returns another instance of the module on the same memory, for
// another goroutine to run: with the same code and table, and with globals
// and tasks of its own. Its start function has run. imports are the host's
// functions for it, as Options.Import has them; nil means those of inst.
//
// Instances of one memory run at the same time only if the memory is
// shared, and each on one goroutine.
func (inst *Instance) Clone(imports func(module, name string, ft FuncType) HostFunc) (*Instance, error) {
	m := inst.Module
	if inst.alone {
		return nil, errors.New("kernel: another instance of one that was to stay alone")
	}
	c := &Instance{Module: m, mem: inst.mem, table: inst.table, starts: inst.starts, resume: inst.resume, task: inst.task,
		host: inst.host, hooks: inst.hooks, stack: inst.stack, detached: inst.detached,
		waiters: inst.waiters, waiter: inst.waiters.newWaiter(), done: inst.done, dropped: make([]bool, len(m.Datas))}
	if imports != nil {
		host, err := resolve(m, imports)
		if err != nil {
			return nil, err
		}
		c.host = host
	}
	if inst.seats != nil {
		c.seats = make([]seat, seatCount)
	}
	c.ctx = make([]uint64, len(inst.ctx))
	copy(c.ctx[ctxMem:ctxExit], inst.ctx[ctxMem:ctxExit])
	copy(c.ctx[ctxTable:ctxArgs], inst.ctx[ctxTable:ctxArgs])
	if err := c.begin(); err != nil {
		return nil, err
	}
	c.waiters.join()
	return c, nil
}

// begin gives the instance's globals their first values and runs the
// module's start function.
func (inst *Instance) begin() error {
	m := inst.Module
	for i, g := range m.Globals {
		v, err := inst.constant(g.Init)
		if err != nil {
			return err
		}
		inst.ctx[ctxGlobals+i] = v
	}
	if m.Start >= 0 {
		if _, err := inst.NewTask().Call(m.Start); err != nil {
			return err
		}
	}
	return nil
}

// Compiled code that runs detached runs as a system call does: the Go
// runtime does not wait for it when it stops the goroutines, as it does to
// collect garbage, and the code goes on in the meantime. That is what the
// instances of a shared memory need. One of them may wait for another, a
// lock's holder say, without ever calling the host; if the holder is in a
// host function when the runtime stops the goroutines, it stays there
// until all have stopped, which the waiting one never would.
//
// Between the two calls the goroutine must not need more stack: swap and
// swapDetached are the only functions that run, and neither asks for any.

//go:linkname entersyscall runtime.entersyscall
func entersyscall()

//go:linkname exitsyscall runtime.exitsyscall
func exitsyscall()

//go:nosplit
func swapDetached(resume uintptr, ctx unsafe.Pointer) {
	entersyscall()
	swap(resume, ctx)
	exitsyscall()
}

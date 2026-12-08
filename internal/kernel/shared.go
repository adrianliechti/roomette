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
// in the order they came. With look they look for it before they sleep.
type waiters struct {
	sync.Mutex
	at   map[uint64][]*waiter
	look bool
}

// A waiter is one instance, or the host for it, while it waits. Its
// channel holds at most the one notification that took it out of the
// line.
type waiter struct {
	wake  chan struct{}
	timer *time.Timer
	look  Look
}

func newWaiter() *waiter { return &waiter{wake: make(chan struct{}, 1)} }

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
	select {
	case <-x.wake:
	default:
	}
	return false
}

// notify takes up to count waiters out of the line at an address and wakes
// them.
func (w *waiters) notify(at uint64, count uint32) uint32 {
	w.Lock()
	defer w.Unlock()
	line := w.at[at]
	n := int(min(uint64(count), uint64(len(line))))
	for _, x := range line[:n] {
		x.wake <- struct{}{}
	}
	if n == len(line) {
		delete(w.at, at)
	} else {
		w.at[at] = line[n:]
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
	w.add(at, self)
	w.Unlock()
	left := time.Duration(timeout)
	var start time.Time
	if w.look {
		// Not past the wait's own time, which then has passed.
		start = time.Now()
		look := self.look.For()
		if timeout > 0 {
			look = min(look, left)
		}
		for len(self.wake) == 0 && time.Since(start) < look {
		}
		left -= time.Since(start)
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
	found := true
	select {
	case <-self.wake:
		if late != nil {
			self.timer.Stop()
		}
	case <-late:
		found = !w.leave(at, self)
	case <-inst.done:
		w.leave(at, self)
		runtime.Goexit()
	}
	if w.look {
		self.look.Waited(time.Since(start), found)
	}
	if !found {
		return waitTimeout
	}
	return waitWoken
}

// Listen has the host wait as memory.atomic.wait does, for whatever else
// it waits for besides: the channel gets the notification that wakes it.
// The host says with Unlisten that it waits no longer, notified or not. One
// goroutine at a time listens for an instance: the one that runs it.
func (inst *Instance) Listen(at uint64) <-chan struct{} {
	inst.waiters.Lock()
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
		waiters: inst.waiters, waiter: newWaiter(), done: inst.done, dropped: make([]bool, len(m.Datas))}
	if imports != nil {
		host, err := resolve(m, imports)
		if err != nil {
			return nil, err
		}
		c.host = host
	}
	c.ctx = make([]uint64, len(inst.ctx))
	copy(c.ctx[ctxMem:ctxExit], inst.ctx[ctxMem:ctxExit])
	copy(c.ctx[ctxTable:ctxArgs], inst.ctx[ctxTable:ctxArgs])
	if err := c.begin(); err != nil {
		return nil, err
	}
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

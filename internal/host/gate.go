package host

import (
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"
)

// A Gate is the lock of one of a guest's CPUs among several, which the
// kernel's code takes and gives up in machine code too, when it runs the
// guest's code itself (a64.Engine.Native, x64.CPU.Native), with what that
// code looks at while it holds it. Machine code that gives the lock up
// wakes nobody: Lock waits by looking again, as Mutex does at first, and
// then by sleeping a little at a time.
type Gate struct {
	word atomic.Uint32 // 1 while the lock is held
	// Asked says that the CPU has been asked to do something before it
	// runs the guest's code again: whoever takes the lock in Go does it,
	// and machine code that finds it set leaves the run to Go.
	Asked atomic.Bool
	// Alone counts the guest's CPUs that wait to run with none of the
	// others in the guest's code: machine code that finds it set leaves
	// the run to Go too.
	Alone *atomic.Int32
	// Held says that machine code left the lock held, and an exit of
	// translated code for Go to take (a64.Engine.Pending): the CPU's own
	// goroutine has the lock then, which only it reads this for.
	Held bool
}

// Where machine code finds the fields of a Gate.
const (
	GateWord  = unsafe.Offsetof(Gate{}.word)
	GateAsked = unsafe.Offsetof(Gate{}.Asked)
	GateAlone = unsafe.Offsetof(Gate{}.Alone)
	GateHeld  = unsafe.Offsetof(Gate{}.Held)
)

func (g *Gate) TryLock() bool { return g.word.CompareAndSwap(0, 1) }

func (g *Gate) Unlock() { g.word.Store(0) }

func (g *Gate) Lock() {
	for i := 0; !g.TryLock(); i++ {
		switch {
		case i < 100:
		case i < 300:
			runtime.Gosched()
		default:
			time.Sleep(time.Duration(min(i-299, 50)) * time.Microsecond)
		}
	}
}

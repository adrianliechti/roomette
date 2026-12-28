//go:build arm64 || amd64

package kernel

import "unsafe"

// Compiled code switches tasks by itself where it can: the import that
// Options.Switch names takes the names of the task that waits and of the one
// to go on, and two numbers that are zero unless only the host can do it. A
// task that waits has a seat, in a place that follows from its name. Where
// the one to go on has none, or that of the one that waits is taken, the
// import asks the host, which has parked its tasks with Park.

const (
	seatBits  = 9
	seatCount = 1 << seatBits
	seatShift = 5 // the size of a seat
	// The number of a name's seat is the first bits of the lower half of
	// this product: the names are addresses at regular distances.
	seatFactor = 0x9e3779b1
	seatSP     = 8  // the task's stack pointer, with what leaving puts on the stack
	seatLimit  = 16 // and what else the context has of it
	seatTask   = 24
)

type seat struct{ name, sp, limit, task uint64 }

var _ [1 << seatShift]byte = [unsafe.Sizeof(seat{})]byte{}

func seatOf(name uint64) uint32 { return uint32(name) * seatFactor >> (32 - seatBits) }

func (inst *Instance) seat(name uint64) *seat { return &inst.seats[seatOf(name)] }

// Park gives task t, which is to wait in the import of Options.Switch that
// the host runs for it, a seat by that name. It reports whether there is one.
func (inst *Instance) Park(name uint64, t *Task) bool {
	if inst.seats == nil || name == 0 {
		return false
	}
	s := inst.seat(name)
	if s.name != 0 {
		return false
	}
	*s = seat{name, uint64(t.sp), t.limit(), t.id}
	return true
}

// Unpark takes the task that waits by that name from its seat, or returns
// nil.
func (inst *Instance) Unpark(name uint64) *Task {
	if inst.seats == nil || name == 0 {
		return nil
	}
	s := inst.seat(name)
	if s.name != name {
		return nil
	}
	t := inst.tasks[s.task]
	t.sp, t.skip, t.parked = uintptr(s.sp), 0, true
	*s = seat{}
	return t
}

// Drop forgets a task that will not run again.
func (inst *Instance) Drop(t *Task) { delete(inst.tasks, t.id) }

func (t *Task) limit() uint64 {
	return uint64(uintptr(unsafe.Pointer(&t.stack[0]))) + stackReserve
}

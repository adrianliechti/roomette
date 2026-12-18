package kernel

import (
	"sync/atomic"
	"time"
)

// A Bell wakes the goroutine that waits at it, for a wait of the host's
// outside the kernel's memory: the idle loop of a guest with one CPU, which
// its devices wake from goroutines of their own. Where the system has
// futexes (hasFutex) the goroutine sleeps in one, which ends its wait at
// the time asked to the microsecond. A Go timer is late there by up to a
// millisecond once the process has nothing else to do, as the runtime then
// sleeps in epoll_wait, whose timeout is in milliseconds: a guest's sleep
// of 100 µs took 1.1 ms. Elsewhere it waits on a channel and a timer.
type Bell struct {
	rung uint32 // atomic: 1 once rung, until a wait takes it
	ch   chan struct{}
}

func NewBell() *Bell { return &Bell{ch: make(chan struct{}, 1)} }

// Ring wakes the goroutine that waits, or has its next wait end at once.
func (b *Bell) Ring() {
	if !hasFutex {
		select {
		case b.ch <- struct{}{}:
		default:
		}
		return
	}
	if atomic.SwapUint32(&b.rung, 1) == 0 {
		futexWake(&b.rung, 1)
	}
}

// Wait waits for the bell to ring, for at most d, and says whether it rang.
// One goroutine at a time waits.
func (b *Bell) Wait(d time.Duration) bool {
	if !hasFutex {
		select {
		case <-b.ch:
			return true
		default:
		}
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-b.ch:
			return true
		case <-t.C:
			return false
		}
	}
	deadline := time.Now().Add(d)
	for {
		if atomic.SwapUint32(&b.rung, 0) != 0 {
			return true
		}
		left := time.Until(deadline)
		if left <= 0 {
			return false
		}
		// A ring between the swap and the futex leaves the word at 1, and
		// the futex returns at once.
		futexWait(&b.rung, 0, left)
	}
}

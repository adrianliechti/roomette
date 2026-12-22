package host

import (
	"runtime"
	"sync/atomic"
	"time"
)

// A Mutex is a lock that goroutines which run guest CPUs share, and hold
// for a few microseconds at a time: a translator's code cache. One that
// finds it held looks again until it is not, and only after a millisecond,
// when whoever holds it does not run, does it sleep in between. Nobody is
// woken, nor given the lock: a sync.Mutex has a goroutine sleep that did
// not get it soon, and gives it the lock once it has waited for a
// millisecond, which the others then wait for until it is awake. On a guest
// with four CPUs that compiles C, which hold the lock for 7 µs on average
// and one time in a thousand for more than 128 µs, one wait in 25 took
// longer than that, and they were more than half of all the waiting.
type Mutex struct{ word atomic.Uint32 }

func (m *Mutex) TryLock() bool {
	return m.word.Load() == 0 && m.word.CompareAndSwap(0, 1)
}

func (m *Mutex) Unlock() { m.word.Store(0) }

func (m *Mutex) Lock() {
	if !m.TryLock() {
		m.wait()
	}
}

// How long wait looks for the lock before it first lets other goroutines
// run, how long until it does again, and how long before it sleeps.
const (
	waitAlone = 20 * time.Microsecond
	waitTurn  = 10 * time.Microsecond
	waitAwake = time.Millisecond
)

// wait takes the lock once it is free. Other goroutines get to run now and
// then: with more CPUs than the Go runtime has processors, the one that
// holds the lock may wait for one.
func (m *Mutex) wait() {
	start := time.Now()
	next := waitAlone
	for {
		for range 8 {
			if m.TryLock() {
				return
			}
			pause()
		}
		switch waited := time.Since(start); {
		case waited > waitAwake:
			time.Sleep(20 * time.Microsecond)
		case waited > next:
			next = waited + waitTurn
			runtime.Gosched()
		}
	}
}

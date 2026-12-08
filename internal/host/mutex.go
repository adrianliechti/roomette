package host

import (
	"runtime"
	"sync"
)

// A Mutex is a lock that goroutines which run guest CPUs share, and hold
// for a few microseconds at a time: a translator's code cache. One that
// finds it held tries again for a while, and lets other goroutines run in
// between, before it sleeps. A sync.Mutex has it sleep right away, and on
// a guest with four CPUs that compiles, the waits for one that the holder
// woke averaged 80 µs, while the holds averaged 2 µs.
type Mutex struct{ mu sync.Mutex }

func (m *Mutex) Lock() {
	for i := 0; !m.mu.TryLock(); i++ {
		if i >= 100 {
			if i >= 300 {
				m.mu.Lock()
				return
			}
			runtime.Gosched()
		}
	}
}

func (m *Mutex) Unlock() { m.mu.Unlock() }

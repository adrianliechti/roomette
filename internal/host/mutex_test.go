package host

import (
	"runtime"
	"sync"
	"testing"
)

// One goroutine at a time has the lock, with a processor for each and with
// one for all of them, where whoever holds it may have to wait its turn.
func TestMutex(t *testing.T) {
	for _, procs := range []int{runtime.GOMAXPROCS(0), 1} {
		was := runtime.GOMAXPROCS(procs)
		var m Mutex
		var all sync.WaitGroup
		n := 0
		for i := range 8 {
			all.Go(func() {
				for k := range 2000 {
					m.Lock()
					n++
					if k%64 == i {
						runtime.Gosched() // with the lock held
					}
					m.Unlock()
				}
			})
		}
		all.Wait()
		runtime.GOMAXPROCS(was)
		if n != 8*2000 {
			t.Errorf("%d processors: %d of %d turns", procs, n, 8*2000)
		}
	}
}

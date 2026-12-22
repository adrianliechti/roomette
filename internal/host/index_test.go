package host

import (
	"math/rand/v2"
	"sync"
	"testing"
)

func TestIndex(t *testing.T) {
	var x Index[int]
	if x.Get(0) != nil {
		t.Fatal("an empty index has something")
	}
	r := rand.New(rand.NewPCG(1, 2))
	for range 20 {
		want := map[uint16]*int{}
		for range r.IntN(600) {
			key := uint16(r.IntN(4096))
			if want[key] == nil {
				want[key] = new(int)
				x.Put(key, want[key])
			}
		}
		for key := range uint16(4096) {
			if x.Get(key) != want[key] {
				t.Fatalf("Get(%d) is wrong with %d things", key, len(want))
			}
		}
		x.Reset()
	}
}

// Readers find what was put before they looked, while more comes.
func TestIndexReaders(t *testing.T) {
	var x Index[uint16]
	var done [4096]sync.WaitGroup
	for i := range done {
		done[i].Add(1)
	}
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for i := range done {
				done[i].Wait()
				for _, key := range []int{0, i / 2, i} {
					if p := x.Get(uint16(key)); p == nil || int(*p) != key {
						t.Errorf("%d is not there", key)
						return
					}
				}
				if p := x.Get(uint16(min(i+3, 4095))); p != nil && int(*p) != min(i+3, 4095) {
					t.Error("found another thing")
				}
			}
		})
	}
	for i := range done {
		k := uint16(i)
		x.Put(k, &k)
		done[i].Done()
	}
	readers.Wait()
}

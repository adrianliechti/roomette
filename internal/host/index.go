package host

import "sync/atomic"

// An Index finds a page's things by a number that each has in the page.
// Get takes no lock. Put and Reset are for whoever holds the lock of the
// page. What Get finds may be out by the time it returns, as it may be for
// one who takes the lock to look, and gives it up.
type Index[T any] struct {
	slots atomic.Pointer[[]indexSlot[T]] // a power of two of them, at most half of them taken
	n     int
}

// An indexSlot's key is there before its thing is, and neither changes.
type indexSlot[T any] struct {
	thing atomic.Pointer[T]
	key   uint16
}

func indexHash(key uint16) int { return int(uint32(key) * 0x9e3779b1 >> 16) }

// Get returns the thing at key, or nil if there is none.
func (x *Index[T]) Get(key uint16) *T {
	p := x.slots.Load()
	if p == nil {
		return nil
	}
	slots := *p
	for i := indexHash(key); ; i++ {
		s := &slots[i&(len(slots)-1)]
		if t := s.thing.Load(); t == nil || s.key == key {
			return t
		}
	}
}

// Put adds thing at key, which has none yet.
func (x *Index[T]) Put(key uint16, thing *T) {
	var slots []indexSlot[T]
	if p := x.slots.Load(); p != nil {
		slots = *p
	}
	if 2*(x.n+1) > len(slots) {
		more := make([]indexSlot[T], max(8, 2*len(slots)))
		for i := range slots {
			if t := slots[i].thing.Load(); t != nil {
				put(more, slots[i].key, t)
			}
		}
		put(more, key, thing)
		x.slots.Store(&more)
	} else {
		put(slots, key, thing)
	}
	x.n++
}

func put[T any](slots []indexSlot[T], key uint16, thing *T) {
	i := indexHash(key)
	for slots[i&(len(slots)-1)].thing.Load() != nil {
		i++
	}
	s := &slots[i&(len(slots)-1)]
	s.key = key
	s.thing.Store(thing)
}

// Reset takes everything out.
func (x *Index[T]) Reset() {
	x.slots.Store(nil)
	x.n = 0
}

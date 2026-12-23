//go:build arm64 || amd64

package a64

import "encoding/binary"

// Loads and stores through one register that does not change between them,
// or by constants only, reach the same page most of the time: the fields of
// a structure, the slots of a stack frame, or an element that is read,
// changed and written back. The first of them looks up the bytes of all,
// which have to be in one page, and leaves what the host adds to the guest
// address in a slot of the state for the others.
//
// If the bytes are in two pages, or the page does not take the stores that
// come later, the block goes on from that access in a copy without any of
// this (page.plain), which looks each address up.

// A lookup is one that several accesses of a block share.
type lookup struct {
	// The address without the constant: the base register, plus with
	// regoff the index register as the instruction extends and shifts it.
	base, rm, option, shift uint8
	regoff                  bool
	write                   bool   // the page takes stores
	live                    bool   // an access still uses it
	lo, hi                  int64  // the bytes that it found, from the base as it was
	moved                   int64  // what the base has gained since
	last                    uint64 // the pc of the last access that uses it
}

// lookups is how many a block has at a time: that of a stack frame and of
// two structures. maxLookup is the most bytes that one finds: the more they
// are, the more often they are in two pages.
const (
	lookups   = 3
	maxLookup = 512
)

// A sharer finds the accesses of a block that share a lookup.
type sharer struct {
	code  []byte // the rest of the block's page
	from  uint64 // the block's pc, where code starts
	looks [lookups]lookup
}

// same reports whether m reaches for the address of l plus a constant.
func (l *lookup) same(m *memOp) bool {
	return l.base == m.Base && l.regoff == m.Regoff &&
		(!m.Regoff || l.rm == m.Rm && l.option == m.Option && l.shift == m.Shift)
}

// share says which lookup the load or store m, instruction n of the block
// at pc, is to use, or -1 for one of its own. first says that the access
// is to make it.
func (s *sharer) share(pc uint64, n int, m *memOp) (i int, first bool) {
	if s.code == nil || m.Kind == MLiteral || m.Prefetch {
		return -1, false
	}
	free := -1
	for i := range s.looks {
		l := &s.looks[i]
		if l.live && pc > l.last {
			l.live = false
		}
		if !l.live {
			free = i
			continue
		}
		if from := l.moved + m.Disp; l.same(m) && (l.write || !m.Store) && from >= l.lo && from+int64(m.Total) <= l.hi {
			return i, false
		}
	}
	if free < 0 {
		return -1, false
	}
	l := lookup{base: m.Base, regoff: m.Regoff, rm: m.Rm, option: m.Option, shift: m.Shift, write: m.Store, live: true,
		lo: m.Disp, hi: m.Disp + int64(m.Total)}
	if !s.extend(&l, pc, n) {
		return -1, false
	}
	s.looks[free] = l
	return free, true
}

// extend adds the accesses after pc to the lookup of the one there, and
// reports whether there are any.
func (s *sharer) extend(l *lookup, pc uint64, n int) bool {
	moved, sure, found := int64(0), true, false
	if ok := l.follow(&moved, s.word(pc)); !ok {
		return false
	}
	for n++; n < maxBlock; n++ {
		if pc += 4; pc>>12 != s.from>>12 {
			break
		}
		inst := s.word(pc)
		if m, plain := DecodeMem(inst); plain && inst>>25&5 == 4 && l.same(&m) && !m.Prefetch && m.Kind != MLiteral {
			lo, hi := min(l.lo, moved+m.Disp), max(l.hi, moved+m.Disp+int64(m.Total))
			// A load looks up a page for a store after it only if the
			// store follows for sure: the page may never be written.
			if hi-lo <= maxLookup && (l.write || !m.Store || sure) {
				l.lo, l.hi, l.last, found = lo, hi, pc, true
				l.write = l.write || m.Store
			}
		}
		if inst>>25&0xf == 10 || inst>>25&0xf == 11 {
			sure = false // a branch, but for a few that are none
		}
		if !l.follow(&moved, inst) {
			break
		}
	}
	return found
}

func (s *sharer) word(pc uint64) uint32 {
	return binary.LittleEndian.Uint32(s.code[pc-s.from:])
}

// ran follows the registers of the lookups past the instruction that the
// block has next.
func (s *sharer) ran(inst uint32) {
	for i := range s.looks {
		if l := &s.looks[i]; l.live && !l.follow(&l.moved, inst) {
			l.live = false
		}
	}
}

// follow adds to moved what inst adds to the base, and reports whether the
// address is still known after it.
func (l *lookup) follow(moved *int64, inst uint32) bool {
	by, ok := adds(inst, l.base)
	if ok && l.regoff && l.rm != 31 {
		var index int64
		if index, ok = adds(inst, l.rm); index != 0 {
			ok = false
		}
	}
	*moved += by
	return ok
}

// adds is what inst adds to general register g, or for 31 to the stack
// pointer, as long as that is a constant. It reports false for whatever
// else inst may do to it, and for the instructions that end a block or that
// it does not know.
func adds(inst uint32, g uint8) (by int64, ok bool) {
	rd, rn := uint8(inst&31), uint8(inst>>5&31)
	switch inst >> 25 & 0xf {
	case 8, 9:
		if rd != g {
			return 0, true
		}
		if inst&0x1f800000 != 0x11000000 {
			return 0, false
		}
		// add, sub of an immediate: with S, 31 is no register.
		if inst>>29&1 != 0 && g == 31 {
			return 0, true
		}
		by = int64(inst >> 10 & 0xfff << (inst >> 22 & 1 * 12))
		if inst>>30&1 != 0 {
			by = -by
		}
		return by, inst>>31 != 0 && rn == g
	case 5, 13:
		if g == 31 {
			// Only add and sub of an extended register write the stack
			// pointer.
			return 0, inst&0x3fe00000 != 0x0b200000 || rd != 31
		}
		return 0, rd != g
	case 7, 15:
		return 0, rd != g || g == 31
	case 10, 11:
		switch {
		case inst&0xff000010 == 0x54000000, inst&0x7e000000 == 0x34000000, inst&0x7e000000 == 0x36000000:
			return 0, true // b.cond, cbz, tbz
		case inst&0xfffff01f == 0xd503201f:
			return 0, g != 30 && g != 17 // hints, of which some sign these
		case inst&0xffffffe0 == 0xd53bd040:
			return 0, rd != g || g == 31 // mrs xt, tpidr_el0
		}
		return 0, false
	case 4, 6, 12, 14:
		m, plain := DecodeMem(inst)
		if !plain {
			return 0, false
		}
		if !m.Store && !m.Vec && !m.Prefetch && g != 31 && (m.Rt == g || m.Kind == MPair && m.Rt2 == g) {
			return 0, false
		}
		if m.Wback && m.Base == g {
			by = m.Wdisp
		}
		return by, true
	}
	return 0, false
}

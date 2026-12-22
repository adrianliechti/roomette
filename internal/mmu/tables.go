// Package mmu is the guest's memory as the kernel's page tables give it to
// user code: the walk of the tables, which the interpreters and the
// translators of both guest architectures share, the pages of a user
// address for an access (Space), and a copy of memory that lives elsewhere
// (Mirror).
package mmu

import "encoding/binary"

// Tables are the Linux-owned four-level page tables at PGD, in the
// physical memory that starts at PhysBase of RAM.
type Tables struct {
	RAM           []byte
	PhysBase, PGD uint64
	Mirror        *Mirror // nil where RAM is the guest's memory itself
}

// U64 is the eight bytes at addr of RAM, current if RAM is a copy.
func (e *Tables) U64(addr uint64) uint64 {
	if e.Mirror != nil {
		e.Mirror.touch(addr>>12, false)
	}
	return binary.LittleEndian.Uint64(e.RAM[addr:])
}

// The bits of a page table entry.
const (
	V = 1 << iota
	R
	W
	X
	U
	G
	A
	D
)

// Walk translates a guest address for an access that the page tables allow
// as they are. Whatever it refuses, the reference decides.
func (e *Tables) Walk(va uint64, need uint64) (ppn uint64, ok bool) {
	ppn, how := e.WalkHow(va, need)
	return ppn, how == WalkOK
}

// UserOffset resolves a user access without populating a TLB or triggering
// store notifications. Backends use it to check a fault against Linux's PTEs.
func (e *Tables) UserOffset(va uint64, access uint32) (uint64, bool) {
	if access >= uint32(len(perms)) || (e.PhysBase|e.PGD)&4095 != 0 ||
		e.PhysBase >= uint64(len(e.RAM)) || e.PGD >= uint64(len(e.RAM))-e.PhysBase {
		return 0, false
	}
	ppn, ok := e.Walk(va, perms[access])
	if !ok {
		return 0, false
	}
	return e.PhysBase + ppn<<12 + (va & 4095), true
}

// How a walk ended.
const (
	WalkOK    = iota
	WalkFault // no page, or one that does not allow the access: a page fault, plainly
	WalkOdd   // anything else, which the reference judges
)

// WalkHow is Walk, and says of an address that it does not translate
// whether that is the page fault that the kernel expects to mend: an entry
// that is not valid, or a page without what the access needs.
func (e *Tables) WalkHow(va uint64, need uint64) (ppn uint64, how int) {
	if va>>48 != 0 || len(e.RAM) < 4096 {
		return 0, WalkOdd
	}
	table := e.PGD
	for level := 3; ; level-- {
		at := e.PhysBase + table + (va>>(12+9*uint(level))&511)*8
		if at < e.PhysBase || at > uint64(len(e.RAM))-8 {
			return 0, WalkOdd
		}
		pte := e.U64(at)
		if pte&V == 0 {
			return 0, WalkFault
		}
		ppn = pte >> 10 & (1<<44 - 1)
		if level == 0 {
			switch {
			case e.PhysBase > uint64(len(e.RAM))-4096 || ppn<<12 > uint64(len(e.RAM))-4096-e.PhysBase:
				return 0, WalkOdd
			case pte&need != need || pte&(R|W) == W:
				return 0, WalkFault
			}
			return ppn, WalkOK
		}
		if pte&(R|W|X) != 0 {
			return 0, WalkOdd
		}
		table = ppn << 12
	}
}

// PageBytes is the page of physical page number ppn.
func (e *Tables) PageBytes(ppn uint64) []byte {
	if e.Mirror != nil {
		e.Mirror.touch(e.PhysBase>>12+ppn, false)
	}
	return e.RAM[e.PhysBase+ppn<<12:][:1<<12]
}

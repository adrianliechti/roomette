package a64

import "github.com/adrianliechti/roomette/internal/mmu"

// The page tables, the bits of their entries and how a walk of them ends,
// as internal/mmu has them.
type pageTables = mmu.Tables

const (
	pteV = mmu.V
	pteR = mmu.R
	pteW = mmu.W
	pteX = mmu.X
	pteU = mmu.U
	pteG = mmu.G
	pteA = mmu.A
	pteD = mmu.D

	walkOK    = mmu.WalkOK
	walkFault = mmu.WalkFault
	walkOdd   = mmu.WalkOdd
)

// untag is the address that va reaches. Linux sets TCR_EL1.TBI0 and clears
// TBI1: the top byte of an address whose bit 55 is clear is no part of it,
// for a branch as for a load or a store, and an address whose bit 55 is set
// is whole, as Linux's untagged_addr() has it. OCaml 5 marks the return
// addresses that its collector scanned with bit 60 and returns through
// them; HWASan keeps a tag in every pointer to data. Translated code looks
// for neither: a tagged address misses every table, and the engine, or the
// interpreter, reaches the address without the tag.
func untag(va uint64) uint64 { return va & uint64(int64(va<<8)>>8) }

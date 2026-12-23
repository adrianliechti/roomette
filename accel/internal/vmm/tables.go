//go:build (linux && (amd64 || arm64)) || (darwin && arm64)

package vmm

import (
	"encoding/binary"
	"slices"
	"unsafe"

	"github.com/adrianliechti/roomette/accel"
)

// The CPU cannot walk Linux's page tables: their format is Roomette's own.
// It runs on shadow tables, which the backend fills from Linux's when user
// code faults. They live in the VM's private memory, where user code
// cannot reach them, and map only what Linux allows.
//
// Linux names every page whose access it takes away, in any address space
// (accel.Invalidation). The tables of an address space so stay valid while
// others run, and its translations in the CPU as well.
type tables struct {
	ram     []byte // Linux's memory
	ramAddr uint64 // where the VM has it

	pages    []table
	pageAddr uint64
	monitor  uint64 // the last entry of every root
	free     []uint32
	fresh    int

	physicalBase uint64
	spaces       [maxSpaces]space
	runs         uint64

	stale invalidations
}

type table [512]uint64

const (
	pageSize  = 4096
	pageMask  = pageSize - 1
	maxSpaces = 16
	// A fault maps the accessible pages next to it as well, up to so many.
	window = 16
	// A range of more bytes drops the tables of its address space instead.
	maxRange = 16 << 20
)

// A space is the shadow of one of Linux's page tables. Its root is the
// page of the same number and is never freed.
type space struct {
	root   uint64   // Linux's, accel.AddressSpace.PageTableRoot
	used   uint64   // the run that last used it, zero if none did
	tables []uint32 // pages below the root

	// The last fault that Linux handles. It has normally provided the page
	// when the space runs again. Mapping it then saves an exit.
	fault  uint64
	access accel.Access
	retry  bool
}

// invalidations are what the monitor has to drop from the CPU's TLB before
// it enters user code.
type invalidations struct {
	pages  []pageOf
	spaces [maxSpaces]bool
}

type pageOf struct {
	space   int
	address uint64
}

// The bits of Linux's page table entries (arch/wasm/include/asm/pgtable.h).
const (
	linuxValid    = 1 << 0
	linuxRead     = 1 << 1
	linuxWrite    = 1 << 2
	linuxExec     = 1 << 3
	linuxUser     = 1 << 4
	linuxAccessed = 1 << 6
	linuxDirty    = 1 << 7
)

// newTables uses memory, which the VM sees at address, for the tables.
// monitor is the last entry of each root: it maps the monitor, or is zero
// where user code has these addresses as well.
func newTables(ram []byte, ramAddr uint64, memory []byte, address uint64, monitor uint64) *tables {
	t := &tables{ram: ram, ramAddr: ramAddr, pageAddr: address, monitor: monitor, fresh: maxSpaces}
	t.pages = unsafe.Slice((*table)(unsafe.Pointer(&memory[0])), len(memory)/pageSize)
	for i := range t.spaces {
		t.pages[i][511] = monitor
	}
	return t
}

func (t *tables) rootAddress(slot int) uint64 { return t.pageAddr + uint64(slot)*pageSize }

// enter returns the slot of an address space. The one that has not run for
// the longest time makes room for a new one.
func (t *tables) enter(s accel.AddressSpace) int {
	if s.PhysicalBase != t.physicalBase {
		t.clearAll()
		t.physicalBase = s.PhysicalBase
	}
	t.runs++
	oldest := 0
	for i := range t.spaces {
		if p := &t.spaces[i]; p.used != 0 && p.root == s.PageTableRoot {
			p.used = t.runs
			return i
		} else if p.used < t.spaces[oldest].used {
			oldest = i
		}
	}
	t.clear(oldest)
	p := &t.spaces[oldest]
	p.root, p.used, p.retry = s.PageTableRoot, t.runs, false
	return oldest
}

// clear drops what is mapped in one address space.
func (t *tables) clear(slot int) {
	s := &t.spaces[slot]
	if len(s.tables) == 0 {
		return // every page needs a table below the root
	}
	t.free = append(t.free, s.tables...)
	s.tables = s.tables[:0]
	t.pages[slot] = table{511: t.monitor}
	t.stale.spaces[slot] = true
}

func (t *tables) clearAll() {
	for slot := range t.spaces {
		t.clear(slot)
	}
}

// allocate returns zero after it had to clear the space itself. A walk that
// holds pointers to its tables then starts again.
func (t *tables) allocate(slot int) uint32 {
	if len(t.free) == 0 && t.fresh == len(t.pages) {
		victim := slot
		for i := range t.spaces {
			if s := &t.spaces[i]; i != slot && len(s.tables) != 0 && (victim == slot || s.used < t.spaces[victim].used) {
				victim = i
			}
		}
		t.clear(victim)
		if victim == slot {
			return 0
		}
	}
	var page uint32
	if n := len(t.free); n != 0 {
		page, t.free = t.free[n-1], t.free[:n-1]
		t.pages[page] = table{}
	} else {
		page = uint32(t.fresh)
		t.fresh++
	}
	t.spaces[slot].tables = append(t.spaces[slot].tables, page)
	return page
}

// leaves returns the table with the entry of address, or nil.
func (t *tables) leaves(slot int, address uint64, create bool) *table {
retry:
	at := &t.pages[slot]
	for shift := 39; shift > 12; shift -= 9 {
		entry := &at[address>>shift&511]
		if *entry == 0 {
			if !create {
				return nil
			}
			page := t.allocate(slot)
			if page == 0 {
				goto retry
			}
			*entry = tableEntry(t.pageAddr + uint64(page)*pageSize)
		}
		at = &t.pages[(*entry&addressMask-t.pageAddr)/pageSize]
	}
	return at
}

// flush drops translations that Linux narrowed or removed.
func (t *tables) flush(change accel.Invalidation) {
	if change.AllSpaces || change.Space.PhysicalBase != t.physicalBase {
		t.clearAll()
		return
	}
	slot := slices.IndexFunc(t.spaces[:], func(s space) bool {
		return s.used != 0 && s.root == change.Space.PageTableRoot
	})
	if slot < 0 {
		return
	}
	if change.End <= change.Start || change.End > userLimit || change.End-change.Start > maxRange {
		t.clear(slot)
		return
	}
	var leaves *table
	for at := change.Start &^ pageMask; at < change.End; at += pageSize {
		if leaves == nil || at>>12&511 == 0 {
			if leaves = t.leaves(slot, at, false); leaves == nil {
				at |= 511 * pageSize // the last page of this table
				continue
			}
		}
		if entry := &leaves[at>>12&511]; *entry != 0 {
			*entry = 0
			t.invalidate(slot, at)
		}
	}
}

func (t *tables) invalidate(slot int, address uint64) {
	if t.stale.spaces[slot] {
		return
	}
	if len(t.stale.pages) == maxStalePages {
		t.stale.spaces[slot] = true
		return
	}
	t.stale.pages = append(t.stale.pages, pageOf{slot, address})
}

// linuxLeaves returns the last of Linux's tables on the way to address.
func (t *tables) linuxLeaves(slot int, address uint64) []byte {
	next := t.spaces[slot].root
	for shift := 39; ; shift -= 9 {
		page := t.linuxPage(next)
		if page == nil || shift == 12 {
			return page
		}
		entry := binary.LittleEndian.Uint64(page[address>>shift&511*8:])
		// Linux has no large pages here.
		if entry&(linuxValid|linuxRead|linuxWrite|linuxExec) != linuxValid {
			return nil
		}
		next = linuxFrame(entry)
	}
}

func linuxFrame(entry uint64) uint64 { return entry >> 10 & (1<<44 - 1) << 12 }

// linuxPage returns a page of Linux's physical memory.
func (t *tables) linuxPage(physical uint64) []byte {
	size := uint64(len(t.ram))
	if physical%pageSize != 0 || t.physicalBase > size || physical > size-t.physicalBase || size-t.physicalBase-physical < pageSize {
		return nil
	}
	return t.ram[t.physicalBase+physical:][:pageSize]
}

// permitted returns the shadow entry for one of Linux's, with every access
// that it allows. Linux itself has to see the first write to a clean page.
func (t *tables) permitted(entry uint64) (shadow uint64, write, exec, ok bool) {
	const required = linuxValid | linuxRead | linuxUser | linuxAccessed
	physical := linuxFrame(entry)
	if entry&required != required || t.linuxPage(physical) == nil {
		return 0, false, false, false
	}
	write = entry&(linuxWrite|linuxDirty) == linuxWrite|linuxDirty
	exec = entry&linuxExec != 0
	return pageEntry(t.ramAddr+t.physicalBase+physical, write, exec), write, exec, true
}

// fault maps the page of a fault and the accessible ones next to it. It
// returns false if Linux does not allow the access, or if the page is
// mapped already and the CPU faults for another reason. code lists the
// pages with new executable mappings.
func (t *tables) fault(slot int, address uint64, access accel.Access) (code [][]byte, ok bool) {
	if address >= userLimit {
		return nil, false
	}
	linux := t.linuxLeaves(slot, address)
	if linux == nil {
		return nil, false
	}
	index := int(address >> 12 & 511)
	wanted, write, exec, ok := t.permitted(binary.LittleEndian.Uint64(linux[index*8:]))
	if !ok || access == accel.Write && !write || access == accel.Execute && !exec {
		return nil, false
	}
	leaves := t.leaves(slot, address, true)
	if leaves[index] == wanted {
		return nil, false
	}
	if leaves[index] != 0 {
		leaves[index] = 0
		t.invalidate(slot, address)
	}
	first := index &^ (window - 1)
	for i := first; i < first+window; i++ {
		if leaves[i] != 0 {
			continue
		}
		entry := binary.LittleEndian.Uint64(linux[i*8:])
		if shadow, _, exec, ok := t.permitted(entry); ok {
			leaves[i] = shadow
			if exec {
				code = append(code, t.linuxPage(linuxFrame(entry)))
			}
		}
	}
	return code, true
}

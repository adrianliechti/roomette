package a64

import "github.com/adrianliechti/roomette/internal/host"

// A guest with one CPU has nothing else that writes its memory while
// translated code runs, so the exclusive monitor is a slot that holds the
// address and size of the last load exclusive, and the ordered loads and
// stores are plain ones. What needs more (pairs, a misaligned address) is
// the reference's.
//
// With several CPUs (Engine.Share) a store exclusive is a compare and swap
// with what the load exclusive read, which the monitor has too: it
// succeeds if the memory holds that again, whatever was there in between.
// The host's own exclusives would not do: its monitor does not last
// through the lookups of an address that translated code makes in between.
// The ordered accesses and the barriers are then the host's.

// exclusiveLSE says whether a store exclusive among several CPUs is the
// host's compare and swap, and not its exclusives in a loop.
var exclusiveLSE = host.ARM64.LSE

// aligned makes an access that is not naturally aligned the reference's,
// which reports it.
func (t *translator) aligned(b uint32, size uint32) {
	if size != 0 {
		t.emit(0x92400000 | (size-1)<<10 | b<<5 | rT1) // and x17, b, #bytes-1
		t.late = append(t.late, late{kind: lateStep, branch: t.cbnz(rT1), k: t.n, pc: t.pc})
	}
}

// ExclKey leaves in rT0 what the monitor holds for an access of 1<<size
// bytes at the address in b: the size is in bits that no address has.
func (t *translator) exclKey(b, size uint32) {
	switch size {
	case 0:
		t.movReg(rT0, b)
	case 1, 2:
		t.emit(0xb2400000 | (5-size)<<16 | b<<5 | rT0) // orr x16, b, #1<<(59+size)
	default:
		t.emit(0xb2400000 | 4<<16 | 1<<10 | b<<5 | rT0) // orr x16, b, #3<<60
	}
}

// atomic translates the exclusive and ordered loads and stores, compare and
// swap, and the atomic memory operations.
func (t *translator) atomic(inst uint32) bool {
	m, ok := access(inst)
	if !ok {
		return false
	}
	size := inst >> 30
	rs, rn, rt := uint8(inst>>16&31), uint8(inst>>5&31), uint8(inst&31)
	base := func(scratch uint32) uint32 {
		if rn == 31 {
			return rSP
		}
		return t.getReg(rn, scratch)
	}
	if m.structs {
		// The V registers are the host's: the instruction runs as it
		// is on the host address, and what it adds to the base
		// register afterwards is added here.
		resume := t.pos()
		t.check(base(rT0), int(m.Total), m.Store, inst, resume)
		t.emit(0x8b000000 | base(rT0)<<16 | rT1<<5 | rT1) // add x17, x17, base
		t.emit(inst&^(1<<23|31<<16|31<<5) | rT1<<5)
		if inst>>23&1 == 0 {
			return true
		}
		b := base(rT0)
		if rs == 31 {
			t.addImm(b, b, int64(m.Total))
		} else {
			t.emit(0x8b000000 | t.getReg(rs, rT2)<<16 | b<<5 | b) // add b, b, xm
		}
		if rn != 31 && gmap[rn]&isMem != 0 {
			t.storeSlot(rT0, memSlot(gmap[rn]))
		}
		return true
	}
	// prepare checks the address and leaves the host's in rT1.
	prepare := func() {
		resume := t.pos()
		b := base(rT0)
		t.aligned(b, size)
		t.check(b, 1<<size, m.Store, inst, resume)
		t.emit(0x8b000000 | base(rT0)<<16 | rT1<<5 | rT1) // add x17, x17, base
	}
	load := 0x39400000 | size<<30 | rT1<<5  // ldr rt, [x17]
	store := 0x39000000 | size<<30 | rT1<<5 // str rt, [x17]

	if inst&0x3f200c00 == 0x38200000 || inst>>23&1 != 0 && inst>>21&1 != 0 {
		// An atomic operation or compare and swap: the host's own, on
		// the host address. Rs and Rt may both be read and written.
		if !host.ARM64.LSE {
			return false
		}
		if inst&0x3f000000 == 0x08000000 {
			if inst>>10&31 != 31 {
				return false
			}
		} else if inst>>26&1 != 0 || inst>>15&1 != 0 && inst>>12&7 != 0 {
			return false
		}
		prepare()
		w := inst&^(31<<5) | rT1<<5
		var slots [2]int
		for i, pos := range [...]uint{16, 0} {
			scratch := [...]uint32{rT0, rT2}[i]
			if g := uint8(inst >> pos & 31); g != 31 {
				h := uint32(gmap[g])
				switch {
				case gmap[g]&isMem == 0:
				case i == 1 && g == uint8(inst>>16&31):
					// Rt is Rs: one register, as on the guest, or
					// the copy that is stored last would undo what
					// the instruction wrote into the other.
					h = rT0
				default:
					slots[i] = memSlot(gmap[g])
					t.loadSlot(scratch, slots[i])
					h = scratch
				}
				w = w&^(31<<pos) | h<<pos
			}
		}
		t.emit(w)
		for i, slot := range slots {
			if slot != 0 {
				t.storeSlot([...]uint32{rT0, rT2}[i], slot)
			}
		}
		return true
	}

	ordered, isLoad := inst>>23&1 != 0, inst>>22&1 != 0
	if inst>>10&31 != 31 || ordered && inst>>15&1 == 0 || (ordered || isLoad) && rs != 31 {
		return false
	}
	shared := t.e.shared
	if shared {
		// The host's own load that acquires and store that releases.
		load, store = 0x08dffc00|size<<30|rT1<<5, 0x089ffc00|size<<30|rT1<<5
	}
	switch {
	case isLoad && ordered: // ldar
		prepare()
		t.setReg(rt, func(h uint32) { t.emit(load | h) })
	case isLoad: // ldxr, ldaxr
		prepare()
		// Before the load, which may change the base register.
		t.exclKey(base(rT0), size)
		t.storeSlot(rT0, slotExcl)
		if inst>>15&1 == 0 {
			load = 0x39400000 | size<<30 | rT1<<5
		}
		if rt == 31 {
			t.emit(load | rT0)
			t.storeSlot(rT0, slotExclWas)
			break
		}
		t.setReg(rt, func(h uint32) {
			t.emit(load | h)
			t.storeSlot(h, slotExclWas)
		})
	case ordered: // stlr
		prepare()
		t.emit(store | t.getReg(rt, rT0))
	default: // stxr, stlxr
		if rs != 31 && (rs == rt || rs == rn) {
			return false
		}
		// As the reference: the monitor decides before the address is
		// looked at, so a store that fails needs no writable page. A key
		// that differs is the reference's to judge: the monitor was
		// cleared, or the address is tagged, and the reference's key is
		// that of the address without its tag.
		resume := t.pos()
		b := base(rT0)
		t.aligned(b, size)
		t.exclKey(b, size)
		t.loadSlot(rT2, slotExcl)
		t.emit(0xca000000 | rT0<<16 | rT2<<5 | rT2) // eor x26, x26, x16
		t.late = append(t.late, late{kind: lateStep, branch: t.cbnz(rT2), k: t.n, pc: t.pc})
		t.check(base(rT0), 1<<size, true, inst, resume)
		t.emit(0x8b000000 | base(rT0)<<16 | rT1<<5 | rT1) // add x17, x17, base
		v := t.getReg(rt, rT2)
		changed := -1
		release := inst >> 15 & 1
		switch {
		case !shared:
			t.emit(0x39000000 | size<<30 | rT1<<5 | v)
			t.emit(0xd2800000 | rT0) // mov x16, #0
		case exclusiveLSE:
			t.loadSlot(rT0, slotExclWas)
			// The value may have changed and come back since LDAXR. Acquire
			// from the release that the successful CAS actually observes.
			t.emit(0x08e07c00 | size<<30 | release<<15 | rT0<<16 | rT1<<5 | v) // casa, casal
			t.loadSlot(rT2, slotExclWas)
			t.emit(0xca000000 | rT0<<16 | rT2<<5 | rT2) // eor x26, x26, x16
			changed = t.cbnz(rT2)
			t.emit(0xd2800000 | rT0) // mov x16, #0
		default:
			// The host's exclusives, in a loop of their own, with two
			// of the guest's registers out of the way for it.
			var free [2]uint32
			for i, h := 0, uint32(0); i < 2; h++ {
				if h != v {
					free[i], i = h, i+1
				}
			}
			was, status := free[0], free[1]
			t.storeSlot(was, slotSpare)
			t.storeSlot(status, slotSpare2)
			t.loadSlot(rT0, slotExclWas)
			again := t.pos()
			t.emit(0x085ffc00 | size<<30 | rT1<<5 | was)   // ldaxr
			t.emit(0xca000000 | rT0<<16 | was<<5 | status) // eor status, was, x16
			differs := t.cbnz(status)
			t.emit(0x08007c00 | size<<30 | release<<15 | status<<16 | rT1<<5 | v) // stxr, stlxr
			t.emit(0x35000000 | uint32(again-t.pos())&0x7ffff<<5 | status)        // cbnz status, again
			t.emit(0xd2800000 | rT0)                                              // mov x16, #0
			stored := t.pos()
			t.emit(0x14000000)
			t.bind(differs)
			t.emit(0xd503305f)       // clrex
			t.emit(0xd2800020 | rT0) // mov x16, #1
			t.bind(stored)
			t.loadSlot(was, slotSpare)
			t.loadSlot(status, slotSpare2)
		}
		if changed >= 0 {
			done := t.pos()
			t.emit(0x14000000)
			t.bind(changed)
			t.emit(0xd2800020 | rT0) // mov x16, #1
			t.bind(done)
		}
		t.emit(0x92800000 | rT2) // mov x26, #-1
		t.storeSlot(rT2, slotExcl)
		t.setReg(rs, func(h uint32) { t.movReg(h, rT0) })
	}
	return true
}

// system translates the system instructions that user code runs often.
func (t *translator) system(inst uint32) bool {
	rt := uint8(inst & 31)
	switch {
	case inst&0xffffffe0 == 0xd53b4200, inst&0xffffffe0 == 0xd53b4420, inst&0xffffffe0 == 0xd53b4400:
		// mrs of nzcv, fpsr, fpcr: the host's hold the guest's.
		return t.rename(inst, []use{{0, fW}})
	case inst&0xffffffe0 == 0xd51b4200, inst&0xffffffe0 == 0xd51b4420: // msr nzcv, msr fpsr
		return t.rename(inst, []use{{0, fR}})
	case inst&0xffffffe0 == 0xd51b4400: // msr fpcr: only what fpcrMask has
		if hostHas.fp&IsaAFP == 0 {
			return false // FIZ, AH and NEP stay with the reference
		}
		x := t.getReg(rt, rT0)
		t.emit(0x926d1c00 | x<<5 | rT1)             // and x17, xt, #0x07f80000
		t.emit(0x926af400 | rT1<<5 | rT1)           // and x17, x17, #~0x00300000
		t.emit(0x92400800 | x<<5 | rT0)             // and x16, xt, #7
		t.emit(0xaa000000 | rT1<<16 | rT0<<5 | rT0) // orr x16, x16, x17
		t.emit(0xd51b4400 | rT0)
	case inst&0xffffffe0 == 0xd53b00e0: // mrs dczid_el0: 64 bytes
		t.setReg(rt, func(h uint32) { t.movConst(h, 4) })
	case inst&0xffffffe0 == 0xd53b0020: // mrs ctr_el0
		t.setReg(rt, func(h uint32) { t.movConst(h, 0x8444c004) })
	case inst&0xfffff0ff == 0xd503309f, inst&0xfffff0ff == 0xd50330bf, inst&0xfffff0ff == 0xd50330df:
		// dsb, dmb, isb: nothing on one CPU, and among several the
		// host's own barrier.
		if t.e.shared && inst&0xfffff0ff != 0xd50330df {
			t.emit(inst)
		}
	case inst&0xfffff0ff == 0xd503305f: // clrex
		t.emit(0x92800000 | rT0) // mov x16, #-1
		t.storeSlot(rT0, slotExcl)
	case dcClean(inst) && rt != 31:
		// dc cvac, cvau, civac: there is nothing to clean, but the
		// address has to be one that the guest may read.
		resume := t.pos()
		t.check(t.getReg(rt, rT0), 1, false, inst, resume)
	case inst&0xffffffe0 == 0xd53be040 && t.e.clock != nil && !t.sv.on: // mrs cntvct_el0
		// It goes on after the exit, with what Go put in the register.
		id := t.exit(exitDesc{kind: xClock, pc: t.pc, inst: inst, k: t.n})
		t.e.exits.at(uint64(id)).resume = t.hotBase + 4*uintptr(t.pos())
	case inst&0xffffffe0 == 0xd50b7420 && rt != 31: // dc zva
		resume := t.pos()
		t.emit(0x927ae400 | t.getReg(rt, rT0)<<5 | rT0) // and x16, xt, #~63
		t.check(rT0, 64, true, inst, resume)
		t.emit(0x927ae400 | t.getReg(rt, rT0)<<5 | rT0)
		t.emit(0x8b000000 | rT0<<16 | rT1<<5 | rT1) // add x17, x17, x16
		for off := int64(0); off < 64; off += 16 {
			t.stpX(rZR, rZR, rT1, off)
		}
	default:
		return false
	}
	return true
}

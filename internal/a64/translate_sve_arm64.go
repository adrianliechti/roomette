package a64

import (
	"math/bits"
	"slices"
)

// SVE on an AArch64 host without it: each instruction becomes AdvSIMD and
// general-register code. A Z register is the V register of its number, as
// it is to the interpreter. The predicates and FFR live in the state while
// translated code runs, two bytes each, as the interpreter has them: an
// instruction loads one into a general register, and where elements of a
// vector have to be chosen, spreads it to a mask of bytes for BIT, BIF and
// AND. A block knows what the predicates that it set itself are, and those
// that are all true need no mask.
//
// Most predicates that a loop reads before it sets them are all true, as
// WHILELO leaves them but for the last round: a block that reads any is
// made twice, once for them all true, and once for any, with a guard in
// front that picks one each time the block starts. The block keeps the
// masks that it made last in a register, and code that sets NZCV or stores
// a predicate from a mask goes if an instruction after it in the block sets
// it again before anything can see it: a compare's, often.
//
// The code needs V registers of its own. A block that has SVE takes those
// that none of its instructions names, saves them in struct kw_regs when it
// starts, and puts them back before each way out of it, so that what the
// guest has in them goes on to the next block or to the engine as it was.

// slotPred is the first of the slots that P0 to P15 and FFR are in.
const slotPred = 1

// slotStraddle keeps the host address of the second page of an access
// that reaches into two, while sveMiss looks for the first.
const slotStraddle = 6

// pFFR is FFR as a predicate.
const pFFR = 16

// predOff is where predicate p is, from rSt.
func predOff(p uint32) int64 { return slotOff(slotPred) + 2*int64(p) }

// sveWords is about the most words of a block with SVE, for the
// predicates that its guard expects; for any predicates it may have three
// times that.
const sveWords = 2500

// sveScratch is the most V registers that a block takes.
const sveScratch = 6

// sveBlock is the translator's part for SVE.
type sveBlock struct {
	on    bool     // the block may have SVE: it saves scratch registers when it starts
	free  []uint32 // the V registers that none of its instructions names
	used  uint32   // the scratch registers that its code uses
	taken int      // of free, by the instruction being translated
	short bool     // the instruction needs more scratch registers than there are
	body  int      // where the code after the saves starts: a loop to the block's start goes there
	// restores is where the block's ways out put back the scratch
	// registers: room for all of them, filled once the block is made.
	restores []int
	know     [17]pknow
	lits     []literal
	mark     int // where the instruction being translated starts
	// spec is set while the block is made for what its guard expects:
	// that each predicate of assume, which it reads before it writes it
	// (written), has all its elements of the size true.
	spec    bool
	written uint32
	assume  [][2]uint32
	// cache is registers that the block keeps for the masks that pmask
	// and pfrom make, with the predicate and the size of elements that
	// each has, until it changes or the code may go back to an
	// instruction's start: after a miss, which puts back what the guest
	// has in them.
	cache  [2]mcache
	ncache int
	next   int // the place of the cache that the next mask takes
	// flags is where the code is that set NZCV for an instruction before,
	// which nothing has read, and own that of the instruction being
	// translated: a branch skips it when another sets NZCV again.
	flags, own [2]int
	// pst is where the code is that stored each predicate from a mask,
	// while nothing has read it; dead is such code of a predicate that
	// was stored again, whose w16 the code that sets NZCV after it
	// reads: it goes when that goes.
	pst     [17]pstore
	dead    [2]int
	patched []patch // branches over code put in for the instruction
	tabs    []table
}

// A pstore is code of sveBlock.pst: fl says that code after it sets NZCV
// from what it leaves in w16.
type pstore struct {
	at, end int
	fl      bool
}

// A patch is a word of code as it was before a branch went in its place.
type patch struct {
	at int
	w  uint32
}

// A table is constants of the block, which the ADR at word at points at.
type table struct {
	at    int
	words []uint32
}

// An mcache is a register of sveBlock.cache.
type mcache struct {
	reg, p, esz uint32
	ok          bool
}

// pknow is what a block knows of a predicate at a place in it: its value,
// or for which sizes of elements it is all true.
type pknow struct {
	known bool
	val   uint16
	all   uint8 // bit esz: every element of 8<<esz bits is active
}

// A literal is a vector constant of the block, loaded by the LDR (literal)
// at word at.
type literal struct {
	at int
	v  vec
}

// vrefs is the set of V registers that an instruction may name: more than
// it does, for what reads fields as registers that are not.
func vrefs(i uint32) uint32 {
	f := func(pos uint) uint32 { return 1 << (i >> pos & 31) }
	switch {
	case i>>25&0xf == 2: // SVE
		r := f(0) | f(5) | f(16) | 1<<(i>>16&15) | 1<<(i>>16&7)
		for k := uint32(1); k < 4; k++ {
			r |= 1 << ((i + k) & 31)
		}
		return r
	case i>>25&7 == 7: // SIMD and floating point
		r := f(0) | f(5) | f(10) | f(16) | 1<<(i>>16&15)
		for k := uint32(1); k < 4; k++ {
			r |= 1 << ((i>>5 + k) & 31)
		}
		return r
	case i>>25&5 == 4 && i>>26&1 != 0: // loads and stores of SIMD and floating-point registers
		r := f(10)
		for k := uint32(0); k < 4; k++ {
			r |= 1 << ((i + k) & 31)
		}
		return r
	}
	return 0
}

// sveScan looks at what the block at t.start may have: SVE, and the V
// registers that it names.
func (t *translator) sveScan(code []byte) {
	t.sv = sveBlock{}
	if t.e.isa&IsaSVE == 0 {
		return
	}
	var refs uint32
	for k := 0; k < maxBlock && 4*k+4 <= len(code); k++ {
		i := le.Uint32(code[4*k:])
		refs |= vrefs(i)
		if i>>25&0xf == 2 {
			t.sv.on = true
		}
		if blockEnds(i) {
			break
		}
	}
	if !t.sv.on {
		return
	}
	for v := uint32(31); v < 32 && len(t.sv.free) < sveScratch; v-- {
		if refs>>v&1 == 0 {
			t.sv.free = append(t.sv.free, v)
		}
	}
	// One for the cache if the instructions keep five.
	if n := len(t.sv.free); n > 5 {
		t.sv.cache[0].reg, t.sv.ncache = t.sv.free[n-1], 1
		t.sv.free = t.sv.free[:n-1]
	}
	// The saves go here, once it is known what they are.
	for range 1 + sveScratch {
		t.emit(0xd503201f)
	}
	t.sv.body = t.pos()
}

// blockEnds says whether instruction i ends any block that has it: B, BL,
// BR, BLR, RET and their forms with pointer authentication, and SVC.
func blockEnds(i uint32) bool {
	return i&0x7c000000 == 0x14000000 || i&0xfe1f0000 == 0xd61f0000 || i&0xffe0001f == 0xd4000001
}

// svePrologue puts the saves of the scratch registers in front of the
// block's code and returns where the block starts.
func (t *translator) svePrologue() int {
	if !t.sv.on {
		return 0
	}
	at := t.sv.body
	if t.sv.used == 0 {
		return at
	}
	// The loads of every way out, and the saves.
	base := 0xf8400000 | uint32(slotOff(slotRegs)&0x1ff)<<12 | rSt<<5 | rT2 // ldur x26, [x27, #slotRegs]
	for _, k := range t.sv.restores {
		t.w[k] = base
		for v := uint32(0); v < 32; v++ {
			if t.sv.used>>v&1 != 0 {
				k++
				t.w[k] = 0x3dc00000 | (RegV+16*v)/16<<10 | rT2<<5 | v // ldr qv, [x26, #RegV+16*v]
			}
		}
	}
	at -= 1 + bits.OnesCount32(t.sv.used)
	t.w[at] = base
	k := at + 1
	for v := uint32(0); v < 32; v++ {
		if t.sv.used>>v&1 != 0 {
			t.w[k] = 0x3d800000 | (RegV+16*v)/16<<10 | rT2<<5 | v // str qv, [x26, #RegV+16*v]
			k++
		}
	}
	return at
}

// sveRestore puts back what the guest has in the scratch registers, before
// a way out of the block: all that any of the block's code takes, which is
// known when all of it is made (svePrologue). A way out that is made
// before later code takes more registers is taken after that code ran too,
// in another round of a block that branches back to its start.
func (t *translator) sveRestore() {
	if !t.sv.on {
		return
	}
	t.sv.restores = append(t.sv.restores, t.pos())
	for range 1 + sveScratch {
		t.emit(0xd503201f) // nop
	}
}

// vtmp takes a scratch V register for the instruction being translated.
func (t *translator) vtmp() uint32 {
	if t.sv.taken == len(t.sv.free) {
		t.sv.short = true
		return 31
	}
	v := t.sv.free[t.sv.taken]
	t.sv.taken++
	t.sv.used |= 1 << v
	return v
}

// vtmps takes n scratch V registers if that leaves keep for the rest of
// the instruction.
func (t *translator) vtmps(n, keep int) ([]uint32, bool) {
	if t.sv.taken+n+keep > len(t.sv.free) {
		return nil, false
	}
	v := make([]uint32, n)
	for k := range v {
		v[k] = t.vtmp()
	}
	return v, true
}

// lit loads the constant v into V register r.
func (t *translator) lit(r uint32, v vec) {
	t.sv.lits = append(t.sv.lits, literal{at: t.pos(), v: v})
	t.emit(0x9c000000 | r) // ldr qr, literal
}

// litDup loads x, of eb bits, into every element of r.
func (t *translator) litDup(r uint32, x uint64, eb uint32) {
	switch {
	case x&Ones(eb) == 0:
		t.emit(0x6f00e400 | r) // movi vr.2d, #0
	case x&Ones(eb) == Ones(eb):
		t.emit(0x6f07e7e0 | r) // movi vr.2d, #-1
	default:
		t.lit(r, splat(x, eb))
	}
}

// adrTable points general register r at a table of words.
func (t *translator) adrTable(r uint32, words []uint32) {
	t.sv.tabs = append(t.sv.tabs, table{at: t.pos(), words: words})
	t.emit(0x10000000 | r) // adr xr, table
}

// svePool emits the block's constants and points their loads at them.
func (t *translator) svePool() {
	if len(t.sv.lits) == 0 && len(t.sv.tabs) == 0 {
		return
	}
	for t.pos()%4 != 0 {
		t.emit(0)
	}
	// A load that a branch over the code took the place of (skip) loads
	// nothing.
	where := map[vec]int{}
	for _, l := range t.sv.lits {
		if t.w[l.at]>>24 != 0x9c {
			continue
		}
		at, ok := where[l.v]
		if !ok {
			at = t.pos()
			where[l.v] = at
			for k := 0; k < 16; k += 4 {
				t.emit(le.Uint32(l.v[k:]))
			}
		}
		t.w[l.at] |= uint32(at-l.at) & 0x7ffff << 5
	}
	var tabs []table
	for _, tb := range t.sv.tabs {
		if t.w[tb.at]&0x9f000000 != 0x10000000 {
			continue
		}
		k := slices.IndexFunc(tabs, func(x table) bool { return slices.Equal(x.words, tb.words) })
		if k < 0 {
			k = len(tabs)
			tabs = append(tabs, table{at: t.pos(), words: tb.words})
			for _, w := range tb.words {
				t.emit(w)
			}
		}
		t.w[tb.at] |= uint32(tabs[k].at-tb.at) & 0x7ffff << 5
	}
}

// The predicates.

// ldP loads predicate p into general register r, and stP stores it.
func (t *translator) ldP(r, p uint32) {
	t.emit(0x78400000 | uint32(predOff(p)&0x1ff)<<12 | rSt<<5 | r)
	t.sv.pst[p] = pstore{}
}

func (t *translator) stP(r, p uint32) {
	t.stored(p)
	t.emit(0x78000000 | uint32(predOff(p)&0x1ff)<<12 | rSt<<5 | r)
	t.sv.written |= 1 << p
	t.drop(p)
}

// stored hears that the code stores the whole of predicate p: the code
// that stored it from a mask before is not needed if nothing has read it
// since, nor the code that set NZCV from it if that goes.
func (t *translator) stored(p uint32) {
	r := t.sv.pst[p]
	t.sv.pst[p] = pstore{}
	switch {
	case r.end == 0:
	case !r.fl:
		t.skip(r.at, r.end)
	case t.sv.flags[0] == r.end && t.sv.flags[1] != 0:
		t.sv.dead = [2]int{r.at, r.end}
	}
}

// skip puts a branch over the code from at to end in its first word.
func (t *translator) skip(at, end int) {
	if end > at {
		t.sv.patched = append(t.sv.patched, patch{at, t.w[at]})
		t.w[at] = 0x14000000 | uint32(end-at) // b end
	}
}

// cached is the register of the cache with the mask of p for elements of
// 8<<esz bits, or 32.
func (t *translator) cached(p, esz uint32) uint32 {
	for _, c := range t.sv.cache[:t.sv.ncache] {
		if c.ok && c.p == p && c.esz == esz {
			return c.reg
		}
	}
	return 32
}

// keep copies the mask in v of p for elements of 8<<esz bits to the cache.
func (t *translator) keep(v, p, esz uint32) {
	if t.sv.ncache == 0 {
		return
	}
	c := &t.sv.cache[t.sv.next%t.sv.ncache]
	t.sv.next++
	c.p, c.esz, c.ok = p, esz, true
	t.sv.used |= 1 << c.reg
	t.vmov(c.reg, v)
}

// drop forgets the masks of predicate p in the cache, or all if p is 32.
func (t *translator) drop(p uint32) {
	for k := range t.sv.cache {
		if p == 32 || t.sv.cache[k].p == p {
			t.sv.cache[k].ok = false
		}
	}
}

// setP sets predicate p to a value known now.
func (t *translator) setP(p uint32, v uint16) {
	r := uint32(rZR)
	if v != 0 {
		t.emit(0x52800000 | uint32(v)<<5 | rT0) // movz w16, #v
		r = rT0
	}
	t.stP(r, p)
	t.sv.know[p] = known(v)
}

// known is the knowledge of a predicate whose value is v.
func known(v uint16) pknow {
	k := pknow{known: true, val: v}
	for esz := range 4 {
		if pm := predMask(8 << esz); v&pm == pm {
			k.all |= 1 << esz
		}
	}
	return k
}

// allTrue says whether every element of 8<<esz bits is active in p: while
// the block is made for what its guard expects, so is one of a predicate
// as the block found it, and the guard expects that.
func (t *translator) allTrue(p, esz uint32) bool {
	k := &t.sv.know[p]
	if k.all>>esz&1 == 0 && t.sv.spec && t.sv.written>>p&1 == 0 && !k.known {
		t.sv.assume = append(t.sv.assume, [2]uint32{p, esz})
		k.all |= 1 << esz
	}
	return k.all>>esz&1 != 0
}

// exactly says whether predicate p is known, as one the block found that
// allTrue expects all true for elements of a size is while the block is
// made for what its guard expects: that it is just that, with the bits
// between them clear (bit 2 of the size in assume).
func (t *translator) exactly(p uint32) bool {
	k := &t.sv.know[p]
	if !k.known && k.all != 0 && t.sv.spec && t.sv.written>>p&1 == 0 {
		esz := uint32(bits.TrailingZeros8(k.all))
		t.sv.assume = append(t.sv.assume, [2]uint32{p, esz | 4})
		*k = known(predMask(8 << esz))
	}
	return k.known
}

// sveGuard emits the test of what the block expects of its predicates, and
// returns the branches that go to its code for any predicates.
func (t *translator) sveGuard() []int {
	// Of each predicate, the smallest elements that it has to be all
	// true for, and just all true for, plus one: all true for elements of
	// a size is all true for larger ones, and just all true for bytes is
	// all true.
	var all, exact [17]uint32
	var ps []uint32
	for _, a := range t.sv.assume {
		p, esz := a[0], a[1]&3+1
		if all[p] == 0 && exact[p] == 0 {
			ps = append(ps, p)
		}
		w := &all[p]
		if a[1]&4 != 0 && esz > 1 {
			w = &exact[p]
		}
		if *w == 0 || esz < *w {
			*w = esz
		}
	}
	var general []int
	for _, p := range ps {
		if all[p] != 0 && (exact[p] == 0 || all[p] < exact[p]) {
			esz := all[p] - 1
			t.ldP(rT0, p)
			if esz != 0 {
				t.logic32(0x32000000, rT0, rT0, uint32(^predMask(8<<esz))*0x10001) // orr w16, w16, #the bits between elements
			}
			t.emit(0x11000400 | rT0<<5 | rT0) // add w16, w16, #1
			general = append(general, t.pos())
			t.emit(0x36800000 | rT0) // tbz w16, #16
		}
		if exact[p] != 0 {
			t.ldP(rT0, p)
			t.logic32(0x52000000, rT0, rT0, uint32(predMask(8<<(exact[p]-1)))*0x10001) // eor w16, w16, #the predicate
			t.emit(0x53000000 | 16<<16 | 15<<10 | rT0<<5 | rT0)                        // lsl w16, w16, #16
			general = append(general, t.pos())
			t.emit(0x35000000 | rT0) // cbnz w16
		}
	}
	return general
}

// noneTrue says whether no element of 8<<esz bits is active in p.
func (t *translator) noneTrue(p, esz uint32) bool {
	k := t.sv.know[p]
	return k.known && k.val&predMask(8<<esz) == 0
}

// forget says that predicate p is not known any more.
func (t *translator) forget(p uint32) {
	t.sv.know[p] = pknow{}
	t.sv.written |= 1 << p
	t.drop(p)
}

// The element masks of predicates: bit k of a predicate is that of byte k.
var (
	bitsB   = vec{1, 2, 4, 8, 16, 32, 64, 128, 1, 2, 4, 8, 16, 32, 64, 128}
	spreadB = vec{0, 0, 0, 0, 0, 0, 0, 0, 1, 1, 1, 1, 1, 1, 1, 1}
	bitsH   = vecOf(0x0040001000040001, 0x4000100004000100)
	bitsS   = vecOf(0x0000001000000001, 0x0000100000000100)
	bitsD   = vecOf(1, 0x100)
)

// pmask sets V register v to the mask of the active elements of 8<<esz
// bits of predicate p: all ones in each, else zero. It takes w16 and
// another scratch register.
func (t *translator) pmask(v, p, esz uint32) {
	if k := t.sv.know[p]; k.known {
		var m vec
		for e := range lanes(8 << esz) {
			if active(k.val, e, 8<<esz) {
				m.put(e, 8<<esz, Ones(8<<esz))
			}
		}
		t.lit(v, m)
		return
	}
	if r := t.cached(p, esz); r < 32 {
		t.vmov(v, r)
		return
	}
	defer t.keep(v, p, esz)
	c := t.vtmp()
	t.ldP(rT0, p)
	switch esz {
	case 0:
		t.emit(0x1e270000 | rT0<<5 | v) // fmov sv, w16
		t.lit(c, spreadB)
		t.emit(0x4e000000 | c<<16 | v<<5 | v) // tbl vv.16b, {vv.16b}, vc.16b
		t.lit(c, bitsB)
	case 1:
		t.emit(0x4e020c00 | rT0<<5 | v) // dup vv.8h, w16
		t.lit(c, bitsH)
	case 2:
		t.emit(0x4e040c00 | rT0<<5 | v) // dup vv.4s, w16
		t.lit(c, bitsS)
	default:
		t.emit(0x4e080c00 | rT0<<5 | v) // dup vv.2d, x16
		t.lit(c, bitsD)
	}
	t.emit(0x4e208c00 | esz<<22 | c<<16 | v<<5 | v) // cmtst vv, vv, vc
}

// pmaskR is a V register with the mask of pmask in it, which the
// instruction only reads: the cache's, or a scratch one.
func (t *translator) pmaskR(p, esz uint32) uint32 {
	if r := t.cached(p, esz); r < 32 && !t.sv.know[p].known {
		return r
	}
	v := t.vtmp()
	t.pmask(v, p, esz)
	return v
}

// pfrom sets predicate p from the mask of elements of 8<<esz bits in V
// register v, and leaves the predicate in w16 too.
func (t *translator) pfrom(p, v, esz uint32) {
	t.stored(p)
	t.forget(p)
	t.keep(v, p, esz)
	at := t.pos()
	c := t.vtmp()
	t.lit(c, [...]vec{bitsB, bitsH, bitsS, bitsD}[esz])
	t.emit(0x4e201c00 | c<<16 | v<<5 | c) // and vc.16b, vv.16b, vc.16b
	v = c
	switch esz {
	case 0:
		for range 3 {
			t.emit(0x4e20bc00 | v<<16 | v<<5 | v) // addp vv.16b, vv.16b, vv.16b
		}
		t.emit(0x0e023c00 | v<<5 | rT0) // umov w16, vv.h[0]
	case 1:
		t.emit(0x4e71b800 | v<<5 | v)   // addv hv, vv.8h
		t.emit(0x0e023c00 | v<<5 | rT0) // umov w16, vv.h[0]
	case 2:
		t.emit(0x4eb1b800 | v<<5 | v)   // addv sv, vv.4s
		t.emit(0x1e260000 | v<<5 | rT0) // fmov w16, sv
	default:
		t.emit(0x5ef1b800 | v<<5 | v)   // addp dv, vv.2d
		t.emit(0x9e660000 | v<<5 | rT0) // fmov x16, dv
	}
	t.emit(0x78000000 | uint32(predOff(p)&0x1ff)<<12 | rSt<<5 | rT0) // sturh w16, p
	t.sv.pst[p] = pstore{at: at, end: t.pos()}
}

// flagsAll sets NZCV to PredTest of the predicate in w16, of elements of
// 8<<esz bits that are all active, as an instruction that sets the flags
// does: N is the first element, Z that none is set, C that the last is
// clear. Bits of w16 between elements are clear.
func (t *translator) flagsAll(esz uint32) {
	defer t.flagCode(t.pos())
	top := uint32(16) - 1<<esz
	t.emit(0x13800000 | rT0<<16 | 1<<10 | rT0<<5 | rT1)   // ror w17, w16, #1
	t.emit(0x13000000 | top<<16 | top<<10 | rT0<<5 | rT2) // sbfx w26, w16, #top, #1
	t.emit(0x0b000000 | rT2<<16 | rT1<<5 | rT1)           // add w17, w17, w26
	t.emit(0x6b00001f | rT2<<16 | rT1<<5)                 // cmp w17, w26
}

// flagsUnder sets NZCV to PredTest of the predicate in w16 under the
// governing one in w17, of elements of 8<<esz bits.
func (t *translator) flagsUnder(esz uint32) {
	defer t.flagCode(t.pos())
	if esz != 0 {
		t.andImm32(rT1, rT1, uint32(predMask(8<<esz))*0x10001)
	}
	t.emit(0x0a000000 | rT1<<16 | rT0<<5 | rT0)          // and w16, w16, w17: x, the active ones that are set
	t.emit(0x5ac00000 | rT1<<5 | rT2)                    // rbit w26, w17
	t.emit(0x5ac01000 | rT2<<5 | rT2)                    // clz w26, w26: the first active element
	t.emit(0x1ac02400 | rT2<<16 | rT0<<5 | rT2)          // lsr w26, w16, w26: bit 0 is the first
	t.emit(0x2a000000 | 31<<10 | rT2<<16 | rT0<<5 | rT2) // orr w26, w16, w26, lsl #31
	t.emit(0x5ac01000 | rT1<<5 | rT1)                    // clz w17, w17: the last active element
	t.emit(0x1ac02000 | rT1<<16 | rT0<<5 | rT1)          // lsl w17, w16, w17: bit 31 is the last
	t.emit(0x13007c00 | 31<<16 | rT1<<5 | rT1)           // asr w17, w17, #31
	t.emit(0x0b000000 | rT1<<16 | rT2<<5 | rT2)          // add w26, w26, w17
	t.emit(0x6b00001f | rT1<<16 | rT2<<5)                // cmp w26, w17
}

// flagsOf sets NZCV to PredTest of the predicate in w16 under predicate g.
func (t *translator) flagsOf(g, esz uint32) {
	if t.allTrue(g, esz) {
		t.flagsAll(esz)
		return
	}
	t.ldP(rT1, g)
	t.flagsUnder(esz)
}

// flagCode says that the code from at to here sets NZCV for the
// instruction being translated, and reads no more than w16 to w26: if
// the next instructions of the block set it again before anything can see
// it, a branch skips that code (flagsAfter).
func (t *translator) flagCode(at int) {
	t.sv.own = [2]int{at, t.pos()}
	for p := range t.sv.pst {
		if r := &t.sv.pst[p]; r.end == at && at != 0 {
			r.fl = true
		}
	}
}

// flagsAfter hears that an instruction was translated: between says that
// it leaves NZCV and the predicates for the next instruction to read
// without leaving the block, and sets that it sets NZCV. The code that set
// NZCV for an instruction before it goes if it does.
func (t *translator) flagsAfter(between, sets bool) {
	f, own := t.sv.flags, t.sv.own
	t.sv.own = [2]int{}
	switch {
	case !between:
		t.sv.flags, t.sv.pst = [2]int{}, [17]pstore{}
	case sets:
		if f[1] != 0 {
			t.skip(f[0], f[1])
			for p := range t.sv.pst {
				if r := &t.sv.pst[p]; r.end == f[0] {
					r.fl = false
				}
			}
			if t.sv.dead[1] == f[0] {
				t.skip(t.sv.dead[0], f[1])
			}
		}
		t.sv.flags = own
	}
}

// between says whether instruction i, not of SVE, leaves NZCV and the
// predicates for the next to read without leaving the block, as ADD, SUB,
// the logical operations and the rest of those with an immediate do, and
// whether it sets NZCV.
func between(i uint32) (ok, sets bool) {
	switch {
	case i&0x1f000000 == 0x11000000, i&0x1f000000 == 0x0b000000: // ADD, SUB, ADDS and SUBS
		return true, i>>29&1 != 0
	case i&0x1f800000 == 0x12000000, i&0x1f000000 == 0x0a000000: // the logical operations
		return true, i>>29&3 == 3 // ANDS, BICS
	case i&0x1c000000 == 0x10000000: // the rest with an immediate: ADR, MOVZ, bitfields
		return true, false
	}
	return false, false
}

// setFlags sets NZCV to a value known now.
func (t *translator) setFlags(nzcv uint32) {
	defer t.flagCode(t.pos())
	t.emit(0x52800000 | nzcv>>16<<5 | 1<<21 | rT0) // movz w16, #nzcv>>16, lsl #16
	t.emit(0xd51b4200 | rT0)                       // msr nzcv, x16
}

// logImm encodes v, the same in both of its halves for an operation of 32
// bits, as N:immr:imms of a logical immediate.
func logImm(v uint64) (uint32, bool) {
	if v == 0 || v == ^uint64(0) {
		return 0, false
	}
	size := uint32(64)
	for size > 2 {
		h := size / 2
		if m := uint64(1)<<h - 1; v&m != v>>h&m {
			break
		}
		size = h
	}
	e := v & (^uint64(0) >> (64 - size))
	ones := uint32(bits.OnesCount64(e))
	pat := uint64(1)<<ones - 1
	for r := uint32(0); r < size; r++ {
		rot := pat
		if r != 0 {
			rot = (pat>>r | pat<<(size-r)) & (^uint64(0) >> (64 - size))
		}
		if rot == e {
			if size == 64 {
				return 1<<12 | r<<6 | (ones - 1), true
			}
			return r<<6 | (^(size-1)<<1)&0x3f | (ones - 1), true
		}
	}
	return 0, false
}

// logic32 emits a logical operation of 32 bits with an immediate, whose
// opcode is that of AND (0x12000000), ORR or EOR.
func (t *translator) logic32(op, d, n, imm uint32) {
	enc, ok := logImm(uint64(imm) | uint64(imm)<<32)
	if !ok {
		panic("a64: no logical immediate")
	}
	t.emit(op | enc<<10 | n<<5 | d)
}

func (t *translator) andImm32(d, n, imm uint32) { t.logic32(0x12000000, d, n, imm) }

// The translations of SVE's instructions, by bits 31 to 29 and 24 of the
// word as sveForms has them.

type sveTrans struct {
	mask, value uint32
	run         func(t *translator, i uint32) bool
}

var sveTranslations = [16][]sveTrans{
	0: {
		{0xff20e000, 0x04000000, (*translator).zBinaryT},
		{0xff20e000, 0x04002000, (*translator).zReduceT},
		{0xff20e000, 0x04008000, (*translator).zShiftT},
		{0xff20e000, 0x0400a000, (*translator).zUnaryT},
		{0xff204000, 0x04004000, (*translator).zMulAddT},
		{0xff20e000, 0x04200000, (*translator).zAddSubT},
		{0xff20fc00, 0x04203000, (*translator).zLogicalT},
		{0xff20f000, 0x04204000, (*translator).zIndexT},
		{0xffa0f800, 0x04205000, (*translator).zAddVLT},
		{0xfffff800, 0x04bf5000, (*translator).zReadVLT},
		{0xff20e000, 0x04208000, (*translator).zShiftUnpredicatedT},
		{0xfffffc00, 0x0420bc00, (*translator).zMovprfxT},
		{0xff20c000, 0x0420c000, (*translator).zCountT},
	},
	1: {
		{0xff3c0000, 0x05000000, (*translator).zBitwiseImmT},
		{0xff300000, 0x05100000, (*translator).zCopyImmT},
		{0xffe0e000, 0x05200000, (*translator).zExtractT},
		{0xff20e000, 0x05202000, (*translator).zPermuteT},
		{0xff20e000, 0x05204000, (*translator).pPermuteT},
		{0xff20e000, 0x05206000, (*translator).zInterleaveT},
		{0xff20c000, 0x05208000, (*translator).zPermutePredicatedT},
		{0xff20c000, 0x0520c000, (*translator).zSelectT},
	},
	2: {
		{0xff000000, 0x24000000, (*translator).zCompareT},
	},
	3: {
		{0xff204000, 0x25000000, (*translator).zCompareT},
		{0xff30c000, 0x25004000, (*translator).pLogicalT},
		{0xff30c000, 0x25104000, (*translator).pBreakT},
		{0xff30c000, 0x2510c000, (*translator).pMiscT},
		{0xff20e000, 0x25200000, (*translator).pWhileT},
		{0xff20c000, 0x25208000, (*translator).pCountT},
		{0xff20c000, 0x2520c000, (*translator).zWideImmT},
	},
	6: {
		{0xff20f800, 0x64200000, (*translator).zMulAddIndexedT},
		{0xff20fc00, 0x64202000, (*translator).zMulIndexedT},
	},
	7: {
		{0xff20e000, 0x65000000, (*translator).zFPUnpredicatedT},
		{0xff38e000, 0x65002000, (*translator).zFPReduceT},
		{0xff3ce000, 0x65102000, (*translator).zFPCompareZeroT},
		{0xff3fe000, 0x65182000, (*translator).zFPAddOrderedT},
		{0xff204000, 0x65004000, (*translator).zFPCompareT},
		{0xff30e000, 0x65008000, (*translator).zFPBinaryT},
		{0xff38e3c0, 0x65188000, (*translator).zFPBinaryImmT},
		{0xff20e000, 0x6500a000, (*translator).zFPUnaryT},
		{0xff200000, 0x65200000, (*translator).zFPMulAddT},
	},
	8:  {{0, 0, (*translator).zLoad32T}},
	9:  {{0, 0, (*translator).zLoad32T}},
	10: {{0, 0, (*translator).zLoadT}},
	11: {{0, 0, (*translator).zLoadT}},
	14: {{0, 0, (*translator).zStoreT}},
	15: {{0, 0, (*translator).zStoreT}},
}

// sve translates an instruction of SVE, or reports false for the
// reference to run it.
func (t *translator) sve(i uint32) bool {
	if !t.sv.on {
		return false
	}
	mark, lates, lits, used, know := t.pos(), len(t.late), len(t.sv.lits), t.sv.used, t.sv.know
	written, assumed, cache, next := t.sv.written, len(t.sv.assume), t.sv.cache, t.sv.next
	pst, dead, tabs := t.sv.pst, t.sv.dead, len(t.sv.tabs)
	t.sv.patched = t.sv.patched[:0]
	mem := i>>29 >= 4
	if mem {
		// A load or store: the code may go back to its start after a
		// miss, or leave the block.
		t.drop(32)
		t.flagsAfter(false, false)
	}
	t.sv.taken, t.sv.short, t.sv.mark = 0, false, mark
	ok := false
	for _, f := range sveTranslations[i>>28&14|i>>24&1] {
		if i&f.mask == f.value {
			ok = f.run(t, i)
			break
		}
	}
	if !ok || t.sv.short {
		t.cut(mark, lates)
		t.sv.lits, t.sv.used, t.sv.know = t.sv.lits[:lits], used, know
		t.sv.written, t.sv.assume = written, t.sv.assume[:assumed]
		t.sv.cache, t.sv.next = cache, next
		t.sv.pst, t.sv.dead, t.sv.tabs = pst, dead, t.sv.tabs[:tabs]
		for k := len(t.sv.patched) - 1; k >= 0; k-- {
			if pa := t.sv.patched[k]; pa.at < len(t.w) {
				t.w[pa.at] = pa.w
			}
		}
		t.sv.own = [2]int{}
		if mem {
			t.drop(32)
		}
		return false
	}
	t.flagsAfter(!mem, t.sv.own[1] != 0)
	return true
}

// Instructions of predicates.

// pMiscT translates PTEST, PTRUE, PTRUES, PFALSE, RDFFR and RDFFRS.
func (t *translator) pMiscT(i uint32) bool {
	d := i & 15
	switch {
	case i&0xffffc21f == 0x2550c000: // PTEST
		g, n := i>>10&15, i>>5&15
		if kg, kn := t.sv.know[g], t.sv.know[n]; kg.known && kn.known {
			t.setFlags(predTest(kg.val, kn.val, 8))
			return true
		}
		t.ldP(rT0, n)
		t.flagsOf(g, 0)
	case i&0xff3efc10 == 0x2518e000: // PTRUE, PTRUES
		eb := esize(i)
		var r uint16
		for e := range int(predCount(i>>5&31, eb)) {
			r |= predBit(e, eb)
		}
		t.setP(d, r)
		if i>>16&1 != 0 {
			t.setFlags(predTest(r, r, eb))
		}
	case i&0xfffffff0 == 0x2518e400: // PFALSE
		t.setP(d, 0)
	case i&0xffbffe10 == 0x2518f000: // RDFFR, RDFFRS of a predicate
		g := i >> 5 & 15
		all := t.allTrue(g, 0)
		t.ldP(rT0, pFFR)
		if !all {
			t.ldP(rT1, g)
			t.emit(0x0a000000 | rT1<<16 | rT0<<5 | rT0) // and w16, w16, w17
		}
		t.stP(rT0, d)
		t.sv.know[d] = t.sv.know[pFFR]
		if !all {
			t.forget(d)
		}
		switch {
		case i>>22&1 == 0:
		case all:
			t.flagsAll(0)
		default:
			t.flagsUnder(0)
		}
	case i&0xfffffff0 == 0x2519f000: // RDFFR
		t.ldP(rT0, pFFR)
		t.stP(rT0, d)
		t.sv.know[d] = t.sv.know[pFFR]
	default:
		return false
	}
	return true
}

// pLogicalT translates AND, BIC, EOR, SEL, ORR, ORN, NOR and NAND of
// predicates, and their forms that set NZCV.
func (t *translator) pLogicalT(i uint32) bool {
	flags := i>>22&1 != 0
	g, n, m, d := i>>10&15, i>>5&15, i>>16&15, i&15
	op := i>>23&1<<2 | i>>9&1<<1 | i>>4&1
	if op == 3 && flags {
		return false
	}
	kg, kn, km := t.sv.know[g], t.sv.know[n], t.sv.know[m]
	if kg.known && kn.known && km.known {
		x, y, z := kn.val, km.val, kg.val
		r := [8]uint16{x & y & z, x &^ y & z, (x ^ y) & z, x&z | y&^z, (x | y) & z, (x | ^y) & z, ^(x | y) & z, ^(x & y) & z}[op]
		t.setP(d, r)
		if flags {
			t.setFlags(predTest(z, r, 8))
		}
		return true
	}
	gAll := t.allTrue(g, 0)
	t.ldP(rT0, n)
	t.ldP(rT1, m)
	all := gAll
	switch op {
	case 0: // AND
		t.emit(0x0a000000 | rT1<<16 | rT0<<5 | rT0)
	case 1: // BIC
		t.emit(0x0a200000 | rT1<<16 | rT0<<5 | rT0)
	case 2: // EOR
		t.emit(0x4a000000 | rT1<<16 | rT0<<5 | rT0)
	case 3: // SEL: n where g, m elsewhere
		t.ldP(rT2, g)
		t.emit(0x0a000000 | rT2<<16 | rT0<<5 | rT0) // and w16, w16, w26
		t.emit(0x0a200000 | rT2<<16 | rT1<<5 | rT1) // bic w17, w17, w26
		t.emit(0x2a000000 | rT1<<16 | rT0<<5 | rT0) // orr w16, w16, w17
		all = true
	case 4: // ORR
		t.emit(0x2a000000 | rT1<<16 | rT0<<5 | rT0)
	case 5: // ORN
		t.emit(0x2a200000 | rT1<<16 | rT0<<5 | rT0)
	case 6, 7: // NOR, NAND
		if op == 6 {
			t.emit(0x2a000000 | rT1<<16 | rT0<<5 | rT0)
		} else {
			t.emit(0x0a000000 | rT1<<16 | rT0<<5 | rT0)
		}
		t.emit(0x2a2003e0 | rT0<<16 | rT0) // mvn w16, w16
		all = false
	}
	if !all || op >= 5 {
		// Only the active elements, and only the bits of a predicate.
		if gAll {
			t.emit(0x53003c00 | rT0<<5 | rT0) // uxth w16, w16
		} else {
			t.ldP(rT1, g)
			t.emit(0x0a000000 | rT1<<16 | rT0<<5 | rT0)
		}
	}
	if flags && !gAll {
		t.ldP(rT1, g)
	}
	t.stP(rT0, d)
	t.forget(d)
	switch {
	case op == 4 && n == m && n == g: // MOV
		t.sv.know[d] = kn
	case op == 0 && n == m && gAll:
		t.sv.know[d] = kn
	}
	switch {
	case !flags:
	case gAll:
		t.flagsAll(0)
	default:
		t.flagsUnder(0)
	}
	return true
}

// pBreakT translates BRKA and BRKB, zeroing or merging, and their forms
// that set NZCV.
func (t *translator) pBreakT(i uint32) bool {
	b, flags, merge := i>>23&1 != 0, i>>22&1 != 0, i>>4&1 != 0
	g, n, d := i>>10&15, i>>5&15, i&15
	if i>>9&1 != 0 || i>>16&15 != 0 || flags && merge {
		return false
	}
	// a is the active elements that are set; the break is at its lowest.
	t.ldP(rT0, n)
	t.ldP(rT1, g)
	t.emit(0x0a000000 | rT1<<16 | rT0<<5 | rT0) // and w16, w16, w17: a
	t.emit(0x51000400 | rT0<<5 | rT2)           // sub w26, w16, #1
	if b {
		t.emit(0x0a200000 | rT0<<16 | rT2<<5 | rT0) // bic w16, w26, w16: below the lowest
	} else {
		t.emit(0x4a000000 | rT2<<16 | rT0<<5 | rT0) // eor w16, w16, w26: up to the lowest
	}
	t.emit(0x0a000000 | rT1<<16 | rT0<<5 | rT0) // and w16, w16, w17
	if merge {
		t.ldP(rT2, d)
		t.emit(0x0a200000 | rT1<<16 | rT2<<5 | rT2) // bic w26, w26, w17
		t.emit(0x2a000000 | rT2<<16 | rT0<<5 | rT0) // orr w16, w16, w26
	}
	t.stP(rT0, d)
	t.forget(d)
	if flags {
		t.flagsUnder(0)
	}
	return true
}

// pPermuteT translates PUNPKLO and PUNPKHI: the bits of a half of Pn, each
// to an even bit.
func (t *translator) pPermuteT(i uint32) bool {
	if i&0x210 != 0 || i>>22&3 != 0 || i>>10&7 != 0 || i>>17&15 != 8 {
		return false
	}
	n, d, hi := i>>5&15, i&15, i>>16&1
	if t.exactly(n) {
		k := t.sv.know[n]
		var r uint16
		for e := range 8 {
			r |= k.val >> (int(hi)*8 + e) & 1 << (2 * e)
		}
		t.setP(d, r)
		return true
	}
	k := t.sv.know[n]
	t.ldP(rT0, n)
	t.emit(0x53000000 | 8*hi<<16 | (8*hi+7)<<10 | rT0<<5 | rT0) // ubfx w16, w16, #8*hi, #8
	for _, s := range []struct{ sh, mask uint32 }{{4, 0x0f0f}, {2, 0x3333}, {1, 0x5555}} {
		t.emit(0x2a000000 | s.sh<<10 | rT0<<16 | rT0<<5 | rT0) // orr w16, w16, w16, lsl #sh
		t.andImm32(rT0, rT0, s.mask*0x10001)
	}
	t.stP(rT0, d)
	// An element of a size that was all true is of twice the size.
	t.sv.know[d] = pknow{all: k.all << 1 & 0xe}
	return true
}

// pWhileT translates WHILELT, WHILELE, WHILELO and WHILELS: the number of
// elements that are active, as a mask of the low bits.
func (t *translator) pWhileT(i uint32) bool {
	if i>>10&1 == 0 {
		return false
	}
	esz, d := i>>22&3, i&15
	sf, unsigned, eq := i>>12&1, i>>11&1 != 0, i>>4&1 != 0
	lanesN := uint32(16) >> esz
	n := t.getReg(uint8(Rn(i)), rT0)
	m := t.getReg(uint8(Rm(i)), rT2)
	t.emit(0x6b000000 | sf<<31 | n<<16 | m<<5 | rT0) // subs x16, xm, xn
	t.emit(0x52800000 | lanesN<<5 | rT1)             // mov w17, #lanes
	if eq {
		cond := uint32(10) // ge
		if unsigned {
			cond = 2 // hs
		}
		t.emit(0xda800000 | rZR<<16 | cond<<12 | rT0<<5 | rT0)      // csinv x16, x16, xzr, cond: -1 if none
		t.emit(0xfa400800 | (lanesN-1)<<16 | cond<<12 | rT0<<5 | 0) // ccmp x16, #lanes-1, #0, cond
		t.emit(0x9a800400 | rT0<<16 | 2<<12 | rT1<<5 | rT0)         // csinc x16, x17, x16, hs
		// Xn counts past the largest Xm there is to the smallest, which
		// is no larger.
		t.emit(0x3100041f | sf<<31 | m<<5) // cmn xm, #1
		top := uint32(6)                   // vs
		if unsigned {
			top = 2 // hs
		}
		t.emit(0x9a800000 | rT0<<16 | top<<12 | rT1<<5 | rT0) // csel x16, x17, x16, top
	} else {
		cond := uint32(12) // gt
		if unsigned {
			cond = 8 // hi
		}
		t.emit(0x9a800000 | rZR<<16 | cond<<12 | rT0<<5 | rT0) // csel x16, x16, xzr, cond
		t.emit(0xf100001f | lanesN<<10 | rT0<<5)               // cmp x16, #lanes
		t.emit(0x9a800000 | rT1<<16 | 3<<12 | rT0<<5 | rT0)    // csel x16, x16, x17, lo
	}
	// The predicate, and NZCV in its top bits, from a table by the
	// number.
	tab := make([]uint32, lanesN+1)
	for c := range tab {
		nzcv := uint32(0x8) // N
		switch {
		case c == 0:
			nzcv = 0x6 // Z, C
		case c < int(lanesN):
			nzcv = 0xa // N, C
		}
		tab[c] = nzcv<<28 | uint32(predMask(8<<esz)&uint16(1<<(c<<esz)-1))
	}
	t.adrTable(rT1, tab)
	t.emit(0xb8607800 | rT0<<16 | rT1<<5 | rT0) // ldr w16, [x17, x16, lsl #2]
	t.stP(rT0, d)
	t.forget(d)
	defer t.flagCode(t.pos())
	t.emit(0xd51b4200 | rT0) // msr nzcv, x16
	return true
}

// popcount16 leaves in w16 the number of bits set of the predicate in w16
// whose bits are those of elements of 8<<esz bits.
func (t *translator) popcount16(esz uint32) {
	switch esz {
	case 2, 3:
		mul, top := uint32(0x1111), uint32(12)
		if esz == 3 {
			mul, top = 0x101, 8
		}
		t.emit(0x52800000 | mul<<5 | rT1)                         // mov w17, #mul
		t.emit(0x1b007c00 | rT1<<16 | rT0<<5 | rT0)               // mul w16, w16, w17
		t.emit(0x53000000 | top<<16 | (top+3)<<10 | rT0<<5 | rT0) // ubfx w16, w16, #top, #4
	default:
		v := t.vtmp()
		t.emit(0x1e270000 | rT0<<5 | v) // fmov sv, w16
		t.emit(0x0e205800 | v<<5 | v)   // cnt vv.8b, vv.8b
		t.emit(0x0e31b800 | v<<5 | v)   // addv bv, vv.8b
		t.emit(0x1e260000 | v<<5 | rT0) // fmov w16, sv
	}
}

// pCountT translates CNTP, INCP and DECP of a register, SETFFR and WRFFR.
func (t *translator) pCountT(i uint32) bool {
	esz := i >> 22 & 3
	op, form, d := i>>16&63, i>>9&127, uint8(Rd(i))
	switch {
	case i == 0x252c9000: // SETFFR
		t.setP(pFFR, 0xffff)
	case i&0xfffffe1f == 0x25289000: // WRFFR
		t.ldP(rT0, i>>5&15)
		t.stP(rT0, pFFR)
		t.sv.know[pFFR] = t.sv.know[i>>5&15]
	case op == 0x20 && form&0x61 == 0x40: // CNTP
		g, n := i>>10&15, i>>5&15
		t.ldP(rT0, n)
		if !t.allTrue(g, esz) {
			t.ldP(rT1, g)
			t.emit(0x0a000000 | rT1<<16 | rT0<<5 | rT0)
		}
		if esz != 0 {
			t.andImm32(rT0, rT0, uint32(predMask(8<<esz))*0x10001)
		}
		t.popcount16(esz)
		t.setReg(d, func(h uint32) { t.movReg(h, rT0) })
	case (op == 0x2c || op == 0x2d) && form == 0x44: // INCP, DECP of a register
		t.ldP(rT0, i>>5&15)
		if esz != 0 {
			t.andImm32(rT0, rT0, uint32(predMask(8<<esz))*0x10001)
		}
		t.popcount16(esz)
		sub := (op & 1) << 30
		t.setReg(d, func(h uint32) {
			x := t.getReg(d, rT1)
			t.emit(0x8b000000 | sub | rT0<<16 | x<<5 | h) // add or sub xh, x, x16
		})
	default:
		return false
	}
	return true
}

// Counts of elements.

// zCountT translates CNTB to CNTD and INCB to DECD of a register.
func (t *translator) zCountT(i uint32) bool {
	eb := esize(i)
	n := predCount(i>>5&31, eb) * uint64(i>>16&15+1)
	d, wide := uint8(Rd(i)), i>>20&1 != 0
	dec, unsigned := i>>11&1 != 0, i>>10&1 != 0
	if i>>12&15 == 12 && wide && !dec && eb > 8 {
		// INCH to DECD of a vector.
		c := t.vtmp()
		t.litDup(c, n, eb)
		op := uint32(0x4e208400) // add
		if unsigned {
			op = 0x6e208400 // sub
		}
		t.v3(op|i>>22&3<<22, Rd(i), Rd(i), c)
		return true
	}
	if i>>12&15 != 14 || dec || !wide && unsigned {
		return false
	}
	switch {
	case !wide:
		t.setReg(d, func(h uint32) { t.movConst(h, n) })
	default:
		v := int64(n)
		if unsigned {
			v = -v
		}
		t.setReg(d, func(h uint32) { t.addImm(h, t.getReg(d, h), v) })
	}
	return true
}

// zAddVLT translates ADDVL and ADDPL.
func (t *translator) zAddVLT(i uint32) bool {
	unit := int64(16)
	if i>>22&1 != 0 {
		unit = 2
	}
	v := int64(Sextend(uint64(i>>5&63), 6)) * unit
	src := func(scratch uint32) uint32 {
		if Rm(i) == 31 {
			return rSP
		}
		return t.getReg(uint8(Rm(i)), scratch)
	}
	if Rd(i) == 31 {
		t.addImm(rSP, src(rT0), v)
		return true
	}
	t.setReg(uint8(Rd(i)), func(h uint32) { t.addImm(h, src(h), v) })
	return true
}

// zReadVLT translates RDVL.
func (t *translator) zReadVLT(i uint32) bool {
	v := Sextend(uint64(i>>5&63), 6) * 16
	t.setReg(uint8(Rd(i)), func(h uint32) { t.movConst(h, v) })
	return true
}

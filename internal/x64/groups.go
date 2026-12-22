package x64

import (
	"math/bits"

	x "golang.org/x/arch/x86/x86asm"
)

// Most of what translated code does besides the guest's own work is to
// look an address up in the table of pages, once for every access. Code
// reaches much of its memory through registers that it changes by constants
// alone for a while: a function's frame through the stack pointer, with the
// pushes and pops before and after it, the fields of one structure, an
// element that it reads and writes again. A group is such accesses of a
// block, whose addresses lie close together. The first of them (the leader)
// looks up the page for all of them at once, and keeps in one of the
// state's places how the host has it; the others take it from there.
//
// The leader's look fails where the bytes that the group reaches are not
// all in one page that the table has: then the rest of the block runs
// from a second copy of its code, in which every access looks for
// itself.

const (
	// maxSpan is the most bytes that the accesses of one group reach:
	// the more, the more often a group's bytes are in two pages, and its
	// block runs the slow copy.
	maxSpan = 1024
	// groupSlots is how many groups may be open at once.
	groupSlots = 4
	// maxReach is the most that a group's bytes are from what its
	// registers say, and that a register is followed for: 32 bits of
	// displacement have the sum of a few.
	maxReach = 1 << 26
)

// A reach is an address: base plus index times scale plus disp, of
// registers as they are where the instruction runs.
type reach struct {
	base  int // a register, or ofPage
	index int // a register, or noIndex
	scale int64
	disp  int64
}

const (
	// ofPage is the base of an address that the instruction has from its
	// own, which counts from the start of the block's page.
	ofPage  = 16
	noIndex = -1
)

// A group is accesses of a block that lie from low to high of what the
// registers of its leader reach.
type group struct {
	// lead is the leader's registers, with the displacement zero: low and
	// high count from there.
	lead      reach
	low, high int64
	write     bool
	first     int // the leader
	last      int
	slot      int // of the groupSlots
	looks     int // how many looks at the table its accesses would take
	of        sum
	from      int64 // what the leader's registers were, from of
}

// A sum is registers of a block by what they had when they last changed by
// something else than a constant: values that a block's code gives them get
// numbers of their own (follow). Two accesses are as far from each other as
// their displacements, and what was added to their registers since, say,
// if they have the same sum.
type sum struct {
	base, index int
	scale       int64
}

// An access is what a translator says of an instruction's memory operand:
// whether it may be in a group, and the bytes that it reaches.
type access struct {
	ok    bool
	size  int
	write bool
}

// A follow is what the registers of a block have: value, plus a constant.
type follow struct {
	value [ofPage + 1]int
	plus  [ofPage + 1]int64
	next  int // the next value's number
}

func (f *follow) begin() {
	for g := range f.value {
		f.value[g], f.plus[g] = g, 0
	}
	f.next = len(f.value)
}

// lose is for a register that gets a value that nothing is known of.
func (f *follow) lose(g int) {
	f.value[g], f.plus[g] = f.next, 0
	f.next++
}

// is is for register g that becomes register h plus a constant.
func (f *follow) is(g, h int, plus int64) {
	if plus += f.plus[h]; plus <= -maxReach || plus >= maxReach {
		f.lose(g)
		return
	}
	f.value[g], f.plus[g] = f.value[h], plus
}

// at says where r is: how far from the sum of which values.
func (f *follow) at(r reach) (sum, int64) {
	s, n := sum{f.value[r.base], noIndex, 0}, f.plus[r.base]+r.disp
	if r.index != noIndex {
		s.index, s.scale = f.value[r.index], r.scale
		n += f.plus[r.index] * r.scale
	}
	return s, n
}

// run follows instruction i.
func (f *follow) run(i *x.Inst) {
	const sp, bp = 4, 5
	wide := func(a x.Arg) (int, bool) {
		r, ok := a.(x.Reg)
		return int(r - x.RAX), ok && r >= x.RAX && r <= x.R15
	}
	switch i.Op {
	case x.PUSH:
		if i.DataSize != 16 {
			f.is(sp, sp, -8)
			return
		}
	case x.POP:
		if g, ok := wide(i.Args[0]); ok && i.DataSize != 16 {
			f.is(sp, sp, 8)
			f.lose(g)
			return
		}
	case x.LEAVE:
		if i.DataSize != 16 {
			f.is(sp, bp, 8)
			f.lose(bp)
			return
		}
	case x.MOV:
		g, ok := wide(i.Args[0])
		if h, from := wide(i.Args[1]); ok && from {
			f.is(g, h, 0)
			return
		}
	case x.ADD, x.SUB:
		g, ok := wide(i.Args[0])
		if n, by := i.Args[1].(x.Imm); ok && by {
			if i.Op == x.SUB {
				n = -n
			}
			f.is(g, g, int64(n))
			return
		}
	case x.INC, x.DEC:
		if g, ok := wide(i.Args[0]); ok {
			by := int64(1)
			if i.Op == x.DEC {
				by = -1
			}
			f.is(g, g, by)
			return
		}
	case x.LEA:
		g, ok := wide(i.Args[0])
		m, _ := i.Args[1].(x.Mem)
		if h, from := wide(m.Base); ok && from && m.Index == 0 && i.AddrSize == 64 {
			f.is(g, h, m.Disp)
			return
		}
	}
	for m := clobbers(i); m != 0; m &= m - 1 {
		f.lose(bits.TrailingZeros16(m))
	}
}

// planGroups finds the groups of a block of n instructions. inst says what
// instruction i is, end where the one after it starts, and acc what the
// translator does with its memory operand. in has a place for each
// instruction, and says the group that its access is in, or -1; to has one
// too, and says where in the group's reach the access is.
func planGroups(n int, inst func(int) *x.Inst, end func(int) int, acc func(int) access, in []int8, to []int32, groups []group) []group {
	groups = groups[:0]
	var f follow
	f.begin()
	open := [groupSlots]int{} // the group that has each place, +1
	for i := range n {
		in[i] = -1
		i0 := inst(i)
		r, ok := reachOf(i0, end(i))
		if ok && r.disp > -maxReach && r.disp < maxReach {
			if a := acc(i); a.ok && a.size > 0 && a.size <= maxSpan {
				in[i], groups = join(groups, &open, &f, r, a, i)
			}
		}
		if g := in[i]; g >= 0 {
			_, at := f.at(r)
			to[i] = int32(at - groups[g].from)
			if i == 0 || in[i-1] != g || !oneRun(inst(i-1), i0) {
				groups[g].looks++
			}
		}
		f.run(i0)
	}
	// A group that takes one look anyway gains nothing.
	for i := range n {
		if g := in[i]; g >= 0 && groups[g].looks < 2 {
			in[i] = -1
		}
	}
	return groups
}

// join puts the access of instruction i, at r, in the group of its sum that
// is open, if it lies close enough, or in a new one, in the place that has
// waited longest for another access.
func join(groups []group, open *[groupSlots]int, f *follow, r reach, a access, i int) (int8, []group) {
	of, lo := f.at(r)
	hi := lo + int64(a.size)
	free := 0
	for s, g := range open {
		if g == 0 {
			free = s
			break
		}
		if groups[g-1].last < groups[open[free]-1].last {
			free = s
		}
	}
	for s, g := range open {
		if g == 0 || groups[g-1].of != of {
			continue
		}
		gr := &groups[g-1]
		l, h := min(gr.low+gr.from, lo), max(gr.high+gr.from, hi)
		if h-l > maxSpan {
			free = s
			break
		}
		gr.low, gr.high, gr.last = l-gr.from, h-gr.from, i
		gr.write = gr.write || a.write
		return int8(g - 1), groups
	}
	r.disp = 0
	_, from := f.at(r)
	groups = append(groups, group{lead: r, low: lo - from, high: hi - from, write: a.write,
		first: i, last: i, slot: free, of: of, from: from})
	open[free] = len(groups)
	return int8(len(groups) - 1), groups
}

// oneRun reports whether the translator makes one look for the stack
// accesses of instruction i and of the one before it, was, group or not
// (translator.stack).
func oneRun(was, i *x.Inst) bool {
	switch _, mem := i.Args[0].(x.Mem); i.Op {
	case x.PUSH:
		_, m := was.Args[0].(x.Mem)
		return was.Op == x.PUSH && !mem && !m
	case x.POP:
		return was.Op == x.POP && !mem
	case x.RET:
		return was.Op == x.POP || was.Op == x.LEAVE
	}
	return false
}

// reachOf returns what the access of i that may be in a group reaches: its
// memory operand, or its access of the stack if it has one. The
// instruction after it is at next.
func reachOf(i *x.Inst, next int) (r reach, ok bool) {
	const sp, bp = 4, 5
	switch i.Op {
	case x.PUSH, x.CALL:
		return reach{sp, noIndex, 0, -8}, true
	case x.POP, x.RET:
		return reach{sp, noIndex, 0, 0}, true
	case x.LEAVE:
		return reach{bp, noIndex, 0, 0}, true
	}
	m, ok := operandOf(i)
	if !ok {
		return r, false
	}
	r = reach{int(m.Base - x.RAX), noIndex, 0, m.Disp}
	switch {
	case m.Base == x.RIP && m.Index == 0:
		return reach{ofPage, noIndex, 0, int64(next) + m.Disp}, true
	case m.Base < x.RAX || m.Base > x.R15:
		return r, false
	case m.Index >= x.RAX && m.Index <= x.R15:
		r.index, r.scale = int(m.Index-x.RAX), int64(m.Scale)
	case m.Index != 0:
		return r, false
	}
	return r, true
}

// operandOf returns the memory operand of i, if it has one that may be in a
// group: an access of i's own (not of the stack's, not of a string's), at
// an address of 64 bits.
func operandOf(i *x.Inst) (m x.Mem, ok bool) {
	switch i.Op {
	case x.LEA, x.NOP, x.PUSH, x.POP, x.CALL, x.RET, x.JMP, x.LEAVE, x.ENTER, x.XLATB,
		x.CLFLUSH, x.PREFETCHT0, x.PREFETCHT1, x.PREFETCHT2, x.PREFETCHNTA, x.PREFETCHW,
		x.LDMXCSR, x.STMXCSR, x.CMPXCHG8B, x.CMPXCHG16B,
		x.MOVSB, x.MOVSW, x.MOVSD, x.MOVSQ, x.STOSB, x.STOSW, x.STOSD, x.STOSQ,
		x.LODSB, x.LODSW, x.LODSD, x.LODSQ, x.CMPSB, x.CMPSW, x.CMPSD, x.CMPSQ,
		x.SCASB, x.SCASW, x.SCASD, x.SCASQ:
		return m, false
	}
	for _, a := range i.Args {
		if a == nil {
			break
		}
		if mm, isMem := a.(x.Mem); isMem {
			if ok {
				return m, false
			}
			m, ok = mm, true
		}
	}
	return m, ok && i.AddrSize == 64 && m.Segment != x.FS && m.Segment != x.GS
}

// groupable reports whether the memory operand of i is at a register of 64
// bits plus a displacement, and may be in a group.
func groupable(i *x.Inst) (base int, disp int64, ok bool) {
	m, ok := operandOf(i)
	if !ok || m.Index != 0 || m.Base < x.RAX || m.Base > x.R15 {
		return 0, 0, false
	}
	return int(m.Base - x.RAX), m.Disp, true
}

// clobbers returns the general registers that instruction i may change, a
// bit for each.
func clobbers(i *x.Inst) uint16 {
	named := func(a x.Arg) uint16 {
		if r, ok := a.(x.Reg); ok {
			if n, _, _ := RegInfo(r); n >= 0 {
				return 1 << n
			}
		}
		return 0
	}
	const (
		ax  = 1 << 0
		dx  = 1 << 2
		all = 1<<16 - 1
	)
	switch i.Op {
	case x.MUL, x.DIV, x.IDIV:
		return ax | dx
	case x.IMUL:
		if i.Args[1] == nil {
			return ax | dx
		}
	case x.CWD, x.CDQ, x.CQO:
		return dx
	case x.CBW, x.CWDE, x.CDQE, x.LAHF:
		return ax
	case x.XCHG, x.XADD, OpMULX:
		return named(i.Args[0]) | named(i.Args[1])
	case x.CMPXCHG:
		return ax | named(i.Args[0])
	case x.MOVSB, x.MOVSW, x.MOVSD, x.MOVSQ, x.STOSB, x.STOSW, x.STOSD, x.STOSQ,
		x.LODSB, x.LODSW, x.LODSD, x.LODSQ, x.CMPSB, x.CMPSW, x.CMPSD, x.CMPSQ,
		x.SCASB, x.SCASW, x.SCASD, x.SCASQ, x.INSB, x.INSW, x.INSD, x.OUTSB, x.OUTSW, x.OUTSD,
		x.LOOP, x.LOOPE, x.LOOPNE, x.XLATB, x.CPUID, x.RDTSC, x.RDTSCP, x.RDPMC, x.RDMSR, x.XGETBV,
		x.SYSCALL, x.SYSRET, x.CMPXCHG8B, x.CMPXCHG16B,
		x.PUSH, x.POP, x.PUSHF, x.PUSHFQ, x.POPF, x.POPFQ, x.CALL, x.RET, x.ENTER, x.LEAVE,
		x.IRET, x.IRETD, x.IRETQ, x.PCMPESTRI, x.PCMPISTRI, x.VPCMPESTRI, x.VPCMPISTRI, x.FNSTSW, x.IN, x.RDRAND:
		return all
	}
	return named(i.Args[0])
}

//go:build arm64 || amd64

package kernel

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"runtime"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
)

// The compiler makes one pass over a function. It keeps the values of the
// operand stack in registers while the code runs straight, and writes them
// to the frame wherever paths meet: at the start of every block, loop and
// if, and before a call. The locals that a function uses most have a
// register of their own for the whole function; the others live in the
// frame. A compiler like LLVM made the module, so what matters is not to
// undo its work: its locals are our registers, and its expressions are
// short.
//
// The machine underneath (machine, in arm64.go and amd64.go) has no opinion
// on any of this. It emits one instruction, or a few, for what it is asked.

// A reg is a general register by its number, or a floating-point register
// by its number plus 32.
type reg int16

const noReg reg = -1

func (r reg) isF() bool { return r >= 32 }

// inF says whether values of type t live in the floating-point registers:
// floats, and vectors, for which those registers are 128 bits wide.
func inF(t ValType) bool { return t == F32 || t == F64 || t == V128 }

// A val is an entry of the operand stack at compile time.
type val struct {
	k     uint8
	t     ValType
	r     reg    // vReg: the register that holds it
	local uint32 // vLocal: the local it is the value of, not read yet
	bits  uint64 // vConst
}

const (
	vConst = iota
	vReg
	vLocal
	vSlot // in the frame, at the slot of its position on the stack
)

// A home is where a local lives: a register of its own, or the frame.
type home struct {
	t   ValType
	r   reg
	off int32 // from the frame pointer, if r is noReg
	// zero says that the body may read the local before it writes it, so
	// that the local has to start as zero (see pin).
	zero bool
}

// A fix is a branch that waits for its target: an instruction, or with base
// an entry of a jump table that starts there.
type fix struct {
	pos  int
	base int // -1 for an instruction
}

type label struct {
	kind   byte
	height int     // of the operand stack at entry
	result ValType // 0 if it has none
	start  int     // lLoop: where it begins
	fixes  []fix   // branches to its end
	elseAt int     // lIf: the branch over the first part
}

const (
	lBlock = iota
	lLoop
	lIf
	lElse
	lFunc
)

// A Hook makes a function ask the host before it runs. The host sees its
// arguments; with CanReturn it may answer for the function, which then does
// not run. With AtLeast the function asks only if its parameter Arg, an
// integer that arrives in a register, is that much or more as an unsigned
// number, and otherwise runs as if it had no hook.
type Hook struct {
	ID        int
	CanReturn bool
	Arg       int
	AtLeast   uint64
}

// hookArg finds the register and the type of the parameter that a hook's
// condition is about.
func hookArg(h Hook, ft *FuncType) (reg, ValType, bool) {
	ints := 0
	for i, t := range ft.Params {
		if t == F32 || t == F64 {
			continue
		}
		if i == h.Arg {
			return argRegs[min(ints, len(argRegs)-1)], t, ints < len(argRegs)
		}
		ints++
	}
	return noReg, 0, false
}

type callFix struct {
	pos    int
	target int // function index, or one of the stubs below
}

// The compiler's own routines, as targets of calls.
const (
	stubCopy = -1 - iota // memory.copy
	stubFill             // memory.fill
	stubOwn              // the first of the runtime's functions; the others follow it
)

// The runtime's own functions: what the code calls as it calls an import,
// for an instruction that waits or that works on the module's data. They
// are the imports after the module's.
const (
	ownNotify = iota // memory.atomic.notify(address, count, offset)
	ownWait32        // memory.atomic.wait32(address, expected, timeout, offset)
	ownWait64
	ownInit // memory.init(to, from, n, segment)
	ownDrop // data.drop(segment)
	ownCount
)

// ownType is what one of the runtime's functions takes and returns.
func (c *compiler) ownType(own int) *FuncType {
	a := c.addrType()
	switch own {
	case ownNotify:
		return &FuncType{Params: []ValType{a, I32, I64}, Results: []ValType{I32}}
	case ownWait32:
		return &FuncType{Params: []ValType{a, I32, I64, I64}, Results: []ValType{I32}}
	case ownWait64:
		return &FuncType{Params: []ValType{a, I64, I64, I64}, Results: []ValType{I32}}
	case ownInit:
		return &FuncType{Params: []ValType{a, I32, I32, I32}}
	}
	return &FuncType{Params: []ValType{I32}}
}

// own emits the call of one of the runtime's functions, whose arguments are
// on the stack but for the last, which the instruction itself names.
func (c *compiler) own(own int, last uint64) {
	ft := c.ownType(own)
	c.push(val{k: vConst, t: ft.Params[len(ft.Params)-1], bits: last})
	c.args(ft)
	c.keepAcross(false)
	c.calls = append(c.calls, callFix{c.call(), stubOwn - own})
	c.keepAcross(true)
	c.result(ft)
}

// A memMode is how the module's code addresses its memory and its table,
// which the machine's instructions for them depend on.
type memMode struct {
	// mem64: an address is 64 bits wide. Of those only the low 32 count,
	// as if the address were 32 bits wide, unless wide is set: then the
	// low maskBits count, for a memory of more than 4 GiB.
	mem64, wide bool
	maskBits    uint
	// table64: so is an index into the table.
	table64 bool
	// alone: no other instance is on the memory (Options.Alone), so that
	// the atomic accesses are plain ones, with nothing to come between
	// the parts of one.
	alone bool
}

// modeOf is the mode for a module with a memory of size bytes.
func modeOf(m *Module, size uint64) (mode memMode) {
	if len(m.Mems) == 1 && m.Mems[0].Is64 {
		mode.mem64 = true
		if size > 1<<32 {
			mode.wide, mode.maskBits = true, uint(bits.Len64(size-1))
		}
	}
	mode.table64 = len(m.Tables) == 1 && m.Tables[0].Is64
	return
}

// reserve is how much address space the memory needs from its start on, so
// that no address the code forms leaves it: the bits of an address that
// count, and an offset of up to 4 GiB after them.
func (mode memMode) reserve() uint64 {
	if mode.wide {
		return 1<<mode.maskBits + 1<<32 + 1<<16
	}
	return 8<<30 + 1<<16
}

// Reserve is how much address space a memory of size bytes needs from its
// start on, as the capacity of Options.Memory: the code is compiled without
// a check on its accesses, and none of them leaves that much.
func (m *Module) Reserve(size uint64) uint64 { return modeOf(m, size).reserve() }

// MaxMemory is the most memory in bytes that the module can have.
func (m *Module) MaxMemory() uint64 {
	if len(m.Mems) != 1 {
		return 0
	}
	limit := uint64(1) << 32
	if m.Mems[0].Is64 {
		limit = 1 << 48
	}
	if m.Mems[0].HasMax && m.Mems[0].Max < limit/pageSize {
		limit = m.Mems[0].Max * pageSize
	}
	return limit
}

type compiler struct {
	machine
	m       *Module
	typeIDs []uint32 // types with the same signature have the same
	hooks   map[int]Hook

	starts []int // where each function begins, imported ones their stubs
	calls  []callFix

	// The function being compiled.
	fn      int
	ft      *FuncType
	body    []byte
	pc      int
	homes   []home
	st      []val
	labels  []label
	free    uint32 // scratch registers not in use, a bit each
	freeF   uint32
	base    int32 // bytes below the frame pointer for saved registers and locals
	vec     bool  // the function has vectors: its slots are 16 bytes
	leaf    bool  // the function calls nothing (pin)
	slots   bool  // the code has used a slot of the operand stack
	trace   bool  // ops is kept, for Disassemble
	ops     []mark
	npin    int    // locals with a register
	saved   []reg  // the registers of locals that the function keeps for its caller
	across  []int  // the locals in registers that a call takes, which keep them in their slots across it
	scratch uint32 // the registers that alloc hands out: scratchMask, but for a leaf's locals
	maxSt   int
	maxOut  int
	dead    bool
	weight  []uint32
	// What pin knows of each local while it reads the body (unread,
	// written or read first), the locals first written in the blocks that
	// are open, and where each block's begin.
	init    []uint8
	written []uint32
	marks   []int
	err     error
}

// acrossCost is what a call costs a local in a register that calls take,
// against a use of one in a slot, in halves: such a local has to be used
// more than acrossCost/2 times as often as the function calls. The calls
// store and load those registers in pairs, beside what they do anyway,
// where a use of a slot is a load on the way of what follows: 1 (2/2) and
// 1/2 measured about alike, 1 % faster than without (mem, switch, net,
// rng), 2 a little less.
var acrossCost uint64 = 2

// zeroLocals has every local start as zero, whether or not the body may
// read it first, as the compiler did before it looked. Tests set it.
var zeroLocals = false

// newCompiler makes a compiler for the module, whose memory has size bytes.
func newCompiler(m *Module, size uint64, alone bool) *compiler {
	c := &compiler{m: m, hooks: map[int]Hook{}}
	c.switches = -1
	c.memMode = modeOf(m, size)
	c.alone = alone
	// Types with the same signature share a number, which is what an
	// indirect call compares.
	for i, t := range m.Types {
		id := uint32(i)
		for j := range i {
			if m.Types[j].equal(t) {
				id = c.typeIDs[j]
				break
			}
		}
		c.typeIDs = append(c.typeIDs, id)
	}
	return c
}

// pieceBytes is how many bytes of function bodies a piece of the module
// has, about: the functions of a piece are compiled together, apart from
// the other pieces'.
const pieceBytes = 64 << 10

// module compiles the module: the machine's own routines, and then the
// functions, whose calls of each other are linked at the end.
//
// A function's code does not depend on where it is, but for those calls
// and for what it reaches of the machine's routines, so the functions are
// compiled several at a time: in pieces of consecutive functions, each by a
// compiler of its own, whose code is joined in the functions' order. The
// code is the same however many compile at a time.
func (c *compiler) module() (st stubs, err error) {
	m := c.m
	c.natives = nativeSlots(m)
	st = c.preamble(m.ImportedFuncs + ownCount)
	c.starts = append(c.starts, st.imports[:m.ImportedFuncs]...)

	type piece struct {
		from, to, size int
		c              *compiler
	}
	var pieces []piece
	for fn := m.ImportedFuncs; fn < len(m.Funcs); {
		p := piece{from: fn}
		for fn < len(m.Funcs) && (p.size == 0 || p.size < pieceBytes) {
			p.size += len(m.Codes[fn-m.ImportedFuncs].Body)
			fn++
		}
		p.to = fn
		pieces = append(pieces, p)
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(runtime.GOMAXPROCS(0), len(pieces)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				k := int(next.Add(1)) - 1
				if k >= len(pieces) {
					return
				}
				p := &pieces[k]
				w := &compiler{m: m, typeIDs: c.typeIDs, hooks: c.hooks}
				w.memMode = c.memMode
				w.grow(p.size)
				for fn := p.from; fn < p.to && w.err == nil; fn++ {
					start := w.pos()
					w.starts = append(w.starts, start+w.function(fn))
				}
				p.c = w
			}
		}()
	}
	wg.Wait()
	total := 0
	for _, p := range pieces {
		total += p.size
	}
	c.grow(total)
	for k := range pieces {
		w := pieces[k].c
		pieces[k].c = nil
		if w.err != nil {
			return st, w.err
		}
		base := c.join(&w.machine)
		for _, s := range w.starts {
			c.starts = append(c.starts, base+s)
		}
		for _, f := range w.calls {
			c.calls = append(c.calls, callFix{base + f.pos, f.target})
		}
	}
	if p := c.problem(); p != "" {
		return st, errors.New("kernel: " + p)
	}
	for _, f := range c.calls {
		switch {
		case f.target == stubCopy:
			c.link(f.pos, st.copy)
		case f.target == stubFill:
			c.link(f.pos, st.fill)
		case f.target <= stubOwn:
			c.link(f.pos, st.imports[m.ImportedFuncs+stubOwn-f.target])
		default:
			c.link(f.pos, c.starts[f.target])
		}
	}
	c.linkStubs()
	return st, nil
}

func (c *compiler) fail(format string, args ...any) {
	if c.err == nil {
		c.err = fmt.Errorf("kernel: function %d at %d: %s", c.fn, c.pc, fmt.Sprintf(format, args...))
	}
}

// Reading the body.

func (c *compiler) u32() uint32 {
	v, n := binary.Uvarint(c.body[min(c.pc, len(c.body)):])
	if n <= 0 {
		c.fail("bad number")
		return 0
	}
	c.pc += n
	return uint32(v)
}

// offset reads the alignment and the offset of a load or a store. The
// offset is less than 4 GiB, as the room after the memory is (reserve).
func (c *compiler) offset() uint64 {
	c.u32()
	v, n := binary.Uvarint(c.body[min(c.pc, len(c.body)):])
	if n <= 0 || v >= 1<<32 {
		c.fail("bad offset, or one of 4 GiB or more")
		return 0
	}
	c.pc += n
	return v
}

// addrType is the type of an address, and of a size of the memory.
func (c *compiler) addrType() ValType {
	if c.mem64 {
		return I64
	}
	return I32
}

func (c *compiler) s64() int64 {
	var v int64
	var shift uint
	for c.pc < len(c.body) {
		b := c.body[c.pc]
		c.pc++
		v |= int64(b&0x7f) << shift
		shift += 7
		if b&0x80 == 0 {
			if shift < 64 && b&0x40 != 0 {
				v |= -1 << shift
			}
			return v
		}
	}
	c.fail("bad number")
	return 0
}

// skip passes the immediates of instruction op, for code that is not
// compiled.
func (c *compiler) skip(op byte) {
	switch {
	case op == 0x02, op == 0x03, op == 0x04:
		c.s64()
	case op == 0x0c, op == 0x0d, op == 0x10, op == 0x12, op >= 0x20 && op <= 0x24:
		c.u32()
	case op == 0x0e:
		for range c.u32() + 1 {
			c.u32()
		}
	case op == 0x11, op == 0x13:
		c.u32()
		c.u32()
	case op >= 0x28 && op <= 0x3e:
		c.u32()
		c.u32()
	case op == 0x3f, op == 0x40:
		c.pc++
	case op == 0x41, op == 0x42:
		c.s64()
	case op == 0x43:
		c.pc += 4
	case op == 0x44:
		c.pc += 8
	case op == 0xfc:
		switch c.u32() {
		case 8:
			c.u32()
			c.pc++
		case 9:
			c.u32()
		case 10:
			c.pc += 2
		case 11:
			c.pc++
		default:
			c.fail("unsupported instruction")
		}
	case op == 0xfd:
		c.skipVector()
	case op == 0xfe:
		if sub := c.u32(); sub == 3 {
			c.pc++
		} else {
			c.u32()
			c.u32()
		}
	}
}

// Registers.

func (c *compiler) alloc(t ValType) reg {
	if inF(t) {
		if c.freeF == 0 {
			c.spillOne(true)
		}
		r := reg(bits.TrailingZeros32(c.freeF))
		c.freeF &^= 1 << r
		return r + 32
	}
	if c.free == 0 {
		c.spillOne(false)
	}
	r := reg(bits.TrailingZeros32(c.free))
	c.free &^= 1 << r
	return r
}

// release gives a register back, if it is one that alloc hands out.
func (c *compiler) release(r reg) {
	switch {
	case r.isF():
		c.freeF |= 1 << (r - 32) & fscratchMask
	case r >= 0:
		c.free |= 1 << r & c.scratch
	}
}

// slotOff is where the value at position p of the operand stack goes in the
// frame. A slot is 8 bytes, or 16 in a function with vectors (wide).
func (c *compiler) slotOff(p int) int32 {
	c.slots = true
	return -(c.base + c.slotSize()*int32(p+1))
}

func (c *compiler) slotSize() int32 {
	if c.vec {
		return 16
	}
	return 8
}

// spillOne writes the deepest value that is in a register to its slot.
func (c *compiler) spillOne(float bool) {
	for i := range c.st {
		if v := &c.st[i]; v.k == vReg && v.r.isF() == float {
			c.storeSlot(v.r, c.slotOff(i), v.t)
			c.release(v.r)
			v.k = vSlot
			return
		}
	}
	c.fail("out of registers")
	if float {
		c.freeF = fscratchMask
	} else {
		c.free = c.scratch
	}
}

// flush puts the first n values of the stack where every path finds them:
// constants stay, everything else goes to its slot.
func (c *compiler) flush(n int) {
	for i := range n {
		v := &c.st[i]
		switch v.k {
		case vReg:
			c.storeSlot(v.r, c.slotOff(i), v.t)
			c.release(v.r)
		case vLocal:
			r := c.localReg(v.local, v.t)
			c.storeSlot(r, c.slotOff(i), v.t)
		default:
			continue
		}
		v.k = vSlot
	}
}

// localReg returns a register that holds local i: its own, or the
// machine's temporary.
func (c *compiler) localReg(i uint32, t ValType) reg {
	h := c.homes[i]
	if h.r != noReg {
		return h.r
	}
	r := tmpReg
	if inF(t) {
		r = tmpF
	}
	c.loadSlot(r, h.off, h.t)
	return r
}

func (c *compiler) push(v val) {
	c.st = append(c.st, v)
	c.maxSt = max(c.maxSt, len(c.st))
}

func (c *compiler) pushReg(r reg, t ValType) { c.push(val{k: vReg, t: t, r: r}) }

func (c *compiler) pop() val {
	if n := len(c.st); n > c.labels[len(c.labels)-1].height {
		v := c.st[n-1]
		c.st = c.st[:n-1]
		return v
	}
	c.fail("operand stack underflow")
	return val{k: vConst, t: I32}
}

// into loads v, which was at position p of the stack, into r.
func (c *compiler) into(r reg, v val, p int) {
	switch v.k {
	case vReg:
		if v.r != r {
			c.movRR(r, v.r)
		}
	case vConst:
		c.movConst(r, v.bits)
	case vLocal:
		if h := c.homes[v.local]; h.r != noReg {
			c.movRR(r, h.r)
		} else {
			c.loadSlot(r, h.off, h.t)
		}
	case vSlot:
		c.loadSlot(r, c.slotOff(p), v.t)
	}
}

// movConst loads the bits of a constant into a register of either kind.
func (c *compiler) movConst(r reg, bits uint64) {
	if r.isF() {
		c.movImm(tmpReg, bits)
		c.movRR(r, tmpReg)
	} else {
		c.movImm(r, bits)
	}
}

// popReg takes the top of the stack in a register. owned says that the
// register is the caller's to change and to release.
func (c *compiler) popReg() (r reg, owned bool) {
	v := c.pop()
	switch v.k {
	case vReg:
		return v.r, true
	case vLocal:
		if h := c.homes[v.local]; h.r != noReg {
			return h.r, false
		}
	}
	r = c.alloc(v.t)
	c.into(r, v, len(c.st))
	return r, true
}

func (c *compiler) top() *val {
	if n := len(c.st); n > c.labels[len(c.labels)-1].height {
		return &c.st[n-1]
	}
	c.fail("operand stack underflow")
	return &val{}
}

// refs says whether the stack still holds the unread value of local i.
func (c *compiler) refs(i uint32) bool {
	for j := len(c.st) - 1; j >= c.labels[len(c.labels)-1].height; j-- {
		if v := &c.st[j]; v.k == vLocal && v.local == i {
			return true
		}
	}
	return false
}

// detach reads the values of local i that are still on the stack, before
// the local changes.
func (c *compiler) detach(i uint32) {
	for j := len(c.st) - 1; j >= c.labels[len(c.labels)-1].height; j-- {
		if v := &c.st[j]; v.k == vLocal && v.local == i {
			r := c.alloc(v.t)
			c.into(r, *v, j)
			*v = val{k: vReg, t: v.t, r: r}
		}
	}
}

// A dest is where a result goes: a register, and if the instruction after
// stores the result in a local with a register of its own, that register,
// with the instruction taken care of.
type dest struct {
	r   reg
	set int // the local, or -1
	tee bool
	pc  int
}

// dst chooses the register for a result of type t. An operand's register
// that the caller owns is taken before a new one.
func (c *compiler) dst(t ValType, x reg, ox bool, y reg, oy bool) dest {
	if c.pc < len(c.body) && (c.body[c.pc] == 0x21 || c.body[c.pc] == 0x22) && !inF(t) {
		save := c.pc
		tee := c.body[c.pc] == 0x22
		c.pc++
		if i := c.u32(); int(i) < len(c.homes) && c.homes[i].r != noReg && !c.refs(i) {
			d := dest{r: c.homes[i].r, set: int(i), tee: tee, pc: c.pc}
			c.pc = save
			return d
		}
		c.pc = save
	}
	switch {
	case ox && x.isF() == inF(t):
		return dest{r: x, set: -1}
	case oy && y.isF() == inF(t):
		return dest{r: y, set: -1}
	}
	return dest{r: c.alloc(t), set: -1}
}

// done releases the operands that are not the result and pushes the result.
func (c *compiler) done(d dest, t ValType, x reg, ox bool, y reg, oy bool) {
	if ox && x != d.r {
		c.release(x)
	}
	if oy && y != d.r && y != x {
		c.release(y)
	}
	switch {
	case d.set < 0:
		c.pushReg(d.r, t)
	default:
		c.pc = d.pc
		if d.tee {
			c.push(val{k: vLocal, t: t, local: uint32(d.set)})
		}
	}
}

// Control flow.

func (c *compiler) kill() {
	c.dead = true
	c.st = c.st[:c.labels[len(c.labels)-1].height]
	c.free, c.freeF = c.scratch, fscratchMask
}

func resultReg(t ValType) reg {
	if inF(t) {
		return fresultReg
	}
	return iresultReg
}

// carry puts the top of the stack where a branch to l wants its result,
// without taking it off.
func (c *compiler) carry(l *label) {
	if l.result != 0 && l.kind != lLoop {
		v := c.top()
		c.into(resultReg(l.result), *v, len(c.st)-1)
	}
}

// branch emits the jump to the label depth levels out. cc is the condition
// to jump on, or always.
func (c *compiler) branch(depth uint32, cc cond) {
	if int(depth) >= len(c.labels) {
		c.fail("branch out of the function")
		return
	}
	l := &c.labels[len(c.labels)-1-int(depth)]
	carries := l.result != 0 && l.kind != lLoop
	skip := -1
	if cc != always && carries {
		skip = c.jcc(cc ^ 1)
		cc = always
	}
	if carries {
		c.carry(l)
	}
	at := c.jcc(cc)
	if l.kind == lLoop {
		c.bind(fix{at, -1}, l.start)
	} else {
		l.fixes = append(l.fixes, fix{at, -1})
	}
	if skip >= 0 {
		c.bind(fix{skip, -1}, c.pos())
	}
}

// end closes the innermost label.
func (c *compiler) end() {
	l := c.labels[len(c.labels)-1]
	if l.kind == lIf && l.elseAt >= 0 {
		// An if without an else has no result, so both paths agree.
		l.fixes = append(l.fixes, fix{l.elseAt, -1})
	}
	reachable := !c.dead
	if reachable && l.result != 0 {
		v := c.pop()
		r := resultReg(l.result)
		c.into(r, v, len(c.st))
		if v.k == vReg && v.r != r {
			c.release(v.r)
		}
	}
	if l.kind == lFunc {
		for _, f := range l.fixes {
			c.bind(f, c.pos())
		}
		c.labels = c.labels[:0]
		return
	}
	c.st = c.st[:l.height]
	c.free, c.freeF = c.scratch, fscratchMask
	c.labels = c.labels[:len(c.labels)-1]
	for _, f := range l.fixes {
		c.bind(f, c.pos())
	}
	c.dead = !reachable && len(l.fixes) == 0
	if l.result != 0 && !c.dead {
		r := resultReg(l.result)
		if r.isF() {
			c.freeF &^= 1 << (r - 32)
		} else {
			c.free &^= 1 << r
		}
		c.pushReg(r, l.result)
	}
}

func (c *compiler) blockType() ValType {
	switch t := c.s64(); t {
	case -64:
		return 0
	case -1:
		return I32
	case -2:
		return I64
	case -3:
		return F32
	case -4:
		return F64
	case -5:
		return V128
	}
	c.fail("block with a type of its own")
	return 0
}

// test compares the top of the stack with zero and returns the condition
// that says it is zero.
func (c *compiler) test() cond {
	x, ox := c.popReg()
	cc := c.cmpZero(x, false)
	if ox {
		c.release(x)
	}
	return cc
}

// Calls.

// args moves the n values on top of the stack to where a callee of type ft
// expects its parameters, and everything below them to the frame.
func (c *compiler) args(ft *FuncType) {
	if slices.Contains(ft.Params, V128) || slices.Contains(ft.Results, V128) {
		c.fail("a call with a vector parameter or result")
		return
	}
	n := len(ft.Params)
	if len(c.st)-c.labels[len(c.labels)-1].height < n {
		c.fail("operand stack underflow")
		return
	}
	first := len(c.st) - n
	c.flush(first)
	type move struct {
		to   reg
		from int // position on the stack
	}
	var moves []move
	ints, floats, onStack := 0, 0, 0
	for i, t := range ft.Params {
		v, p := c.st[first+i], first+i
		float := t == F32 || t == F64
		switch {
		case float && floats < len(fargRegs):
			moves = append(moves, move{fargRegs[floats], p})
			floats++
		case !float && ints < len(argRegs):
			moves = append(moves, move{argRegs[ints], p})
			ints++
		default:
			// On the stack: now, while every source is still whole.
			r := tmpReg
			if float {
				r = tmpF
			}
			if v.k == vReg {
				r = v.r
			} else {
				c.into(r, v, p)
			}
			c.storeOut(r, int32(8*onStack), t)
			onStack++
		}
	}
	c.maxOut = max(c.maxOut, onStack)
	// The moves between registers first, each when nothing still needs
	// what it overwrites; a cycle is broken through the temporary.
	source := func(m move) reg {
		v := c.st[m.from]
		switch v.k {
		case vReg:
			return v.r
		case vLocal:
			return c.homes[v.local].r
		}
		return noReg
	}
	pending := moves[:0:0]
	for _, m := range moves {
		if s := source(m); s != noReg && s != m.to {
			pending = append(pending, m)
		}
	}
	for len(pending) > 0 {
		progress := false
		for i := 0; i < len(pending); i++ {
			m := pending[i]
			blocked := false
			for j, o := range pending {
				if j != i && source(o) == m.to {
					blocked = true
				}
			}
			if !blocked {
				c.movRR(m.to, source(m))
				pending = append(pending[:i], pending[i+1:]...)
				progress = true
				i--
			}
		}
		if !progress {
			// Everything left is part of a cycle: free one register.
			m := pending[0]
			s := source(m)
			t := tmpReg
			if s.isF() {
				t = tmpF
			}
			c.movRR(t, s)
			for j := range pending {
				if v := &c.st[pending[j].from]; source(pending[j]) == s {
					*v = val{k: vReg, t: v.t, r: t}
				}
			}
		}
	}
	for _, m := range moves {
		if source(m) == noReg {
			c.into(m.to, c.st[m.from], m.from)
		}
	}
	c.st = c.st[:first]
	c.free, c.freeF = c.scratch, fscratchMask
}

// A tail call (return_call, return_call_indirect) takes the caller's frame
// away and jumps to the callee, which returns to the caller's caller: a
// chain of them does not grow the stack. One whose callee takes arguments
// on the stack, which would go where the caller's own may still be read, is
// a call and a return instead.

// tailable says whether a function of type ft may end this one, as a tail
// call has it: both return the same.
func (c *compiler) tailable(ft *FuncType) bool {
	if !slices.Equal(ft.Results, c.ft.Results) {
		c.fail("tail call of a function that returns something else")
		return false
	}
	return true
}

// stacked says whether a call of type ft passes some of its arguments on the
// stack.
func stacked(ft *FuncType) bool {
	ints, floats := 0, 0
	for _, t := range ft.Params {
		if t == F32 || t == F64 {
			floats++
		} else {
			ints++
		}
	}
	return ints > len(argRegs) || floats > len(fargRegs)
}

// returnNow returns from the function with what is on top of the stack.
func (c *compiler) returnNow() {
	c.branch(uint32(len(c.labels)-1), always)
	c.kill()
}

// result pushes what a call of type ft returned.
func (c *compiler) result(ft *FuncType) {
	if len(ft.Results) == 1 {
		t := ft.Results[0]
		r := resultReg(t)
		if r.isF() {
			c.freeF &^= 1 << (r - 32)
		} else {
			c.free &^= 1 << r
		}
		c.pushReg(r, t)
	}
}

// Locals.

// What pin knows of a local as it reads the body.
const (
	initUnread  = iota // nothing read or wrote it where the body is now
	initWritten        // a write in a block that is still open comes first
	initRead           // a read may come before any write
)

// pin chooses the locals that get a register: the integer ones that the
// body touches most, with what is inside a loop counting for more.
//
// It also finds the locals that have to start as zero, which WebAssembly
// says all of them do: those that the body may read before it writes them.
// A function sets most of its locals before it reads them, and one that
// returns early reads few, so the others are left as they are, and a call
// does not store to the whole of a frame that it will not use. A write
// counts for the reads that follow it in its block, sub-blocks included,
// which it comes before on every path: a block is entered at its start
// alone, and a branch leaves a block or begins a loop again. After the
// end of the block, or in the other arm of its if, a path may have missed
// the write, and the local counts as unread again.
func (c *compiler) pin(code *Code) {
	nparams := len(c.ft.Params)
	n := nparams + len(code.Locals)
	if cap(c.weight) < n {
		c.weight = make([]uint32, n)
		c.init = make([]uint8, n)
	}
	w, init := c.weight[:n], c.init[:n]
	clear(w)
	clear(init)
	c.written, c.marks = c.written[:0], c.marks[:0]
	// leave ends a block, or the first arm of an if: its writes count no
	// longer.
	leave := func(mark int) {
		for _, i := range c.written[mark:] {
			if init[i] == initWritten {
				init[i] = initUnread
			}
		}
		c.written = c.written[:mark]
	}
	c.body, c.pc = code.Body, 0
	var loops [64]bool
	depth, inLoops := 0, uint(0)
	c.vec = slices.Contains(code.Locals, V128)
	calls := false     // the function calls: it is no leaf
	callW := uint32(0) // the calls that return, weighed as the uses of locals are
	for c.pc < len(c.body) && c.err == nil {
		op := c.body[c.pc]
		c.pc++
		switch op {
		case 0xfd:
			c.vec = true
		case 0x10, 0x11, 0x12, 0x13:
			calls = true
			if op <= 0x11 {
				callW += 1 << min(3*inLoops, 12)
			}
		case 0xfc, 0xfe:
			// memory.init and data.drop, and the atomic notify and
			// waits, call the runtime's functions. memory.copy and
			// memory.fill call stubs that keep leafRegs.
			save := c.pc
			sub := c.u32()
			if op == 0xfc && (sub == 8 || sub == 9) || op == 0xfe && sub <= 2 {
				calls = true
				callW += 1 << min(3*inLoops, 12)
			}
			c.pc = save
		case 0x02, 0x03, 0x04:
			if depth < len(loops) {
				loops[depth] = op == 0x03
			}
			depth++
			if op == 0x03 {
				inLoops++
			}
			c.marks = append(c.marks, len(c.written))
		case 0x05:
			if len(c.marks) > 0 {
				leave(c.marks[len(c.marks)-1])
			}
		case 0x0b:
			if depth--; depth >= 0 && depth < len(loops) && loops[depth] {
				inLoops--
			}
			if len(c.marks) > 0 {
				leave(c.marks[len(c.marks)-1])
				c.marks = c.marks[:len(c.marks)-1]
			}
		case 0x20, 0x21, 0x22:
			save := c.pc
			if i := c.u32(); int(i) < n {
				w[i] += 1 << min(3*inLoops, 12)
				switch {
				case init[i] != initUnread:
				case op == 0x20:
					init[i] = initRead
				default:
					init[i] = initWritten
					// A write of the function's own block holds to its end.
					if len(c.marks) > 0 {
						c.written = append(c.written, i)
					}
				}
			}
			c.pc = save
		}
		c.skip(op)
	}
	type cand struct {
		i int
		w uint32
	}
	var cands []cand
	typeOf := func(i int) ValType {
		if i < nparams {
			return c.ft.Params[i]
		}
		return code.Locals[i-nparams]
	}
	for i := range n {
		if t := typeOf(i); (t == I32 || t == I64) && w[i] >= 3 {
			cands = append(cands, cand{i, w[i]})
		}
	}
	sort.Slice(cands, func(a, b int) bool { return cands[a].w > cands[b].w })
	// A leaf, which calls nothing that would take them, has its first
	// locals in scratch registers, which it need not keep for its caller;
	// alloc has the others.
	c.leaf = !calls
	pins := pinRegs
	if !calls {
		pins = append(leafRegs[:len(leafRegs):len(leafRegs)], pinRegs...)
		// Not one that a parameter arrives in: the parameters move to
		// their homes one after the other.
		ints := 0
		for _, t := range c.ft.Params {
			if t != F32 && t != F64 {
				ints++
			}
		}
		for _, r := range leafMore {
			if !slices.Contains(argRegs[:min(ints, len(argRegs))], r) {
				pins = append(pins, r)
			}
		}
	} else {
		// A function that calls has its first locals in pinRegs, and the
		// ones after them in leafRegs if they are used often enough, as
		// often as it calls (acrossCost): a call stores those registers to
		// their slots, and loads them back after it (keepAcross).
		more := 0
		for k := len(pinRegs); k < len(cands) && more < len(leafRegs) && 2*uint64(cands[k].w) > uint64(callW)*acrossCost; k++ {
			more++
		}
		pins = append(pinRegs[:len(pinRegs):len(pinRegs)], leafRegs[:more]...)
	}
	cands = cands[:min(len(cands), len(pins))]
	c.scratch = scratchMask
	c.saved = c.saved[:0]
	for _, r := range pins[:len(cands)] {
		if slices.Contains(pinRegs, r) {
			c.saved = append(c.saved, r)
		} else {
			c.scratch &^= 1 << r
		}
	}

	c.homes = c.homes[:0]
	for i := range n {
		c.homes = append(c.homes, home{t: typeOf(i), r: noReg, zero: init[i] == initRead})
	}
	for k, cd := range cands {
		c.homes[cd.i].r = pins[k]
	}
	// The frame: the saved registers, then the locals without one. A
	// parameter that arrived on the stack stays where it is.
	c.npin = len(cands)
	c.base = 8 * int32(len(c.saved))
	c.across = c.across[:0]
	ints, floats, onStack := 0, 0, 0
	for i := range n {
		h := &c.homes[i]
		float := h.t == F32 || h.t == F64
		stacked := false
		if i < nparams {
			switch {
			case float && floats < len(fargRegs):
				floats++
			case !float && ints < len(argRegs):
				ints++
			default:
				stacked = true
			}
		}
		switch {
		case h.r != noReg:
			if stacked {
				onStack++
			}
			if calls && !slices.Contains(pinRegs, h.r) {
				c.across = append(c.across, i)
			}
		case stacked:
			h.off = int32(16 + 8*onStack)
			onStack++
		case h.t == V128:
			c.base += 16
			h.off = -c.base
		default:
			c.base += 8
			h.off = -c.base
		}
	}
	// A call takes the registers of these: they have slots too, next to
	// each other, which the call stores them to in pairs (keepAcross).
	for _, i := range c.across {
		c.base += 8
		c.homes[i].off = -c.base
	}
}

// keepAcross stores the registers of the locals that a call takes to their
// slots, before the call, or loads them back after it.
func (c *compiler) keepAcross(load bool) {
	for k := 0; k < len(c.across); k++ {
		h := c.homes[c.across[k]]
		if k+1 < len(c.across) {
			if h2 := c.homes[c.across[k+1]]; h2.off == h.off-8 && c.pairSlots(load, h2.r, h.r, h2.off) {
				k++
				continue
			}
		}
		if load {
			c.loadSlot(h.r, h.off, h.t)
		} else {
			c.storeSlot(h.r, h.off, h.t)
		}
	}
}

// function compiles function fn, which the module defines, and returns
// where its callers enter it, in units of pos from where its code begins:
// past the prologue, for a function that needs no frame.
func (c *compiler) function(fn int) (entry int) {
	start := c.pos()
	code := &c.m.Codes[fn-c.m.ImportedFuncs]
	c.fn, c.ft = fn, &c.m.Types[c.m.Funcs[fn]]
	if len(c.ft.Results) > 1 {
		c.fail("more than one result")
		return
	}
	if slices.Contains(c.ft.Params, V128) || slices.Contains(c.ft.Results, V128) {
		c.fail("a vector parameter or result")
		return
	}
	c.pin(code)
	if c.vec {
		if p := c.vectorProblem(); p != "" {
			c.fail("vectors on %s", p)
		}
	}
	if c.err != nil {
		return
	}
	c.body, c.pc = code.Body, 0
	c.st, c.labels = c.st[:0], c.labels[:0]
	c.free, c.freeF = c.scratch, fscratchMask
	c.maxSt, c.maxOut, c.dead, c.slots = 0, 0, false, false
	calls := len(c.calls)
	_, hooked := c.hooks[fn]
	if hook, ok := c.hooks[fn]; ok {
		if _, _, ok := hookArg(hook, c.ft); hook.AtLeast != 0 && !ok {
			c.fail("a hook with a condition on what is no integer parameter in a register")
			return
		}
		c.hook(hook, c.ft)
	}
	saved := c.saved
	frame := c.enter(saved)
	body := c.pos()
	// The parameters go home, the other locals start as zero.
	ints, floats, onStack := 0, 0, 0
	for i := range c.homes {
		h := c.homes[i]
		float := h.t == F32 || h.t == F64
		if i >= len(c.ft.Params) {
			switch {
			case !h.zero && !zeroLocals:
			case h.r != noReg:
				c.movImm(h.r, 0)
			case h.t == V128:
				c.zeroSlot(h.off)
				c.zeroSlot(h.off + 8)
			default:
				c.zeroSlot(h.off)
			}
			continue
		}
		var from reg = noReg
		switch {
		case float && floats < len(fargRegs):
			from = fargRegs[floats]
			floats++
		case !float && ints < len(argRegs):
			from = argRegs[ints]
			ints++
		default:
			if h.r != noReg {
				c.loadSlot(h.r, int32(16+8*onStack), h.t)
			}
			onStack++
			continue
		}
		if h.r != noReg {
			c.movRR(h.r, from)
		} else {
			c.storeSlot(from, h.off, h.t)
		}
	}
	var result ValType
	if len(c.ft.Results) == 1 {
		result = c.ft.Results[0]
	}
	c.labels = append(c.labels, label{kind: lFunc, result: result})

	for len(c.labels) > 0 && c.err == nil {
		if c.pc >= len(c.body) {
			c.fail("body ends inside a block")
			return
		}
		op := c.body[c.pc]
		c.pc++
		if c.dead {
			// Nothing reaches this: only the structure matters.
			switch op {
			case 0x02, 0x03, 0x04:
				c.skip(op)
				c.labels = append(c.labels, label{kind: lBlock, height: len(c.st), elseAt: -1})
			case 0x05:
				c.otherwise()
			case 0x0b:
				c.end()
			default:
				c.skip(op)
			}
			continue
		}
		if c.trace {
			c.ops = append(c.ops, mark{c.pc - 1, c.pos()})
		}
		c.instruction(op)
	}
	if c.trace {
		c.ops = append(c.ops, mark{-1, c.pos()})
	}
	// A leaf that keeps nothing for its caller and has nothing in its
	// frame (no local, no slot, no parameter on the stack, no call, not
	// even of a stub, which takes the link register) needs no frame:
	// its callers enter it past the prologue, and it returns as it is.
	if c.leaf && !hooked && len(saved) == 0 && c.base == 0 && !c.slots && c.maxOut == 0 && onStack == 0 && len(c.calls) == calls {
		c.ret()
		return body - start
	}
	c.leave(frame, saved, c.base+c.slotSize()*int32(c.maxSt)+8*int32(c.maxOut))
	return 0
}

// otherwise is the else of an if.
func (c *compiler) otherwise() {
	l := &c.labels[len(c.labels)-1]
	if l.kind != lIf {
		// The else of an if that nothing reaches.
		return
	}
	if !c.dead {
		if l.result != 0 {
			v := c.pop()
			c.into(resultReg(l.result), v, len(c.st))
		}
		l.fixes = append(l.fixes, fix{c.jcc(always), -1})
	}
	c.bind(fix{l.elseAt, -1}, c.pos())
	l.elseAt, l.kind = -1, lElse
	c.dead = false
	c.st = c.st[:l.height]
	c.free, c.freeF = c.scratch, fscratchMask
}

// instruction compiles one instruction that can be reached.
func (c *compiler) instruction(op byte) {
	switch {
	case op == 0x00: // unreachable
		c.trap(trapUnreachable)
		c.kill()
	case op == 0x01: // nop
	case op == 0x02, op == 0x03: // block, loop
		t := c.blockType()
		c.flush(len(c.st))
		l := label{kind: lBlock, height: len(c.st), result: t, elseAt: -1}
		if op == 0x03 {
			l.kind, l.start = lLoop, c.pos()
		}
		c.labels = append(c.labels, l)
	case op == 0x04: // if
		t := c.blockType()
		cc := c.test()
		c.open(t, cc)
	case op == 0x05:
		c.otherwise()
	case op == 0x0b:
		c.end()
	case op == 0x0c: // br
		c.branch(c.u32(), always)
		c.kill()
	case op == 0x0d: // br_if
		depth := c.u32()
		c.branch(depth, c.test()^1)
	case op == 0x0e: // br_table
		n := c.u32()
		targets := make([]uint32, n+1)
		for i := range targets {
			targets[i] = c.u32()
		}
		x, ox := c.popReg()
		if int(targets[n]) >= len(c.labels) {
			c.fail("branch out of the function")
			return
		}
		if l := &c.labels[len(c.labels)-1-int(targets[n])]; l.result != 0 && l.kind != lLoop {
			if x == resultReg(l.result) {
				// The result goes where the index is.
				other := c.alloc(I32)
				c.movRR(other, x)
				if ox {
					c.release(x)
				}
				x, ox = other, true
			}
			c.carry(l)
		}
		base := c.jumpTable(x, int(n))
		if ox {
			c.release(x)
		}
		for i, depth := range targets {
			if int(depth) >= len(c.labels) {
				c.fail("branch out of the function")
				return
			}
			l := &c.labels[len(c.labels)-1-int(depth)]
			f := fix{base + i*jumpEntry, base}
			if l.kind == lLoop {
				c.bind(f, l.start)
			} else {
				l.fixes = append(l.fixes, f)
			}
		}
		c.kill()
	case op == 0x0f: // return
		c.returnNow()
	case op == 0x10, op == 0x12: // call, return_call
		tail := op == 0x12
		fn := int(c.u32())
		if fn >= len(c.m.Funcs) {
			c.fail("call of an unknown function")
			return
		}
		ft := &c.m.Types[c.m.Funcs[fn]]
		if tail && !c.tailable(ft) {
			return
		}
		c.args(ft)
		if tail && !stacked(ft) {
			c.unwind(c.saved)
			c.calls = append(c.calls, callFix{c.jump(), fn})
			c.kill()
			return
		}
		if !tail {
			c.keepAcross(false)
		}
		c.calls = append(c.calls, callFix{c.call(), fn})
		if !tail {
			c.keepAcross(true)
		}
		c.result(ft)
		if tail {
			c.returnNow()
		}
	case op == 0x11, op == 0x13: // call_indirect, return_call_indirect
		tail := op == 0x13
		ti := c.u32()
		if c.u32() != 0 || int(ti) >= len(c.m.Types) {
			c.fail("indirect call through another table, or of an unknown type")
			return
		}
		if c.typeIDs[ti] >= 1<<12 {
			// An ARM64 host compares it with an immediate of 12 bits.
			c.fail("indirect call of type %d: more signatures than an indirect call tells apart", ti)
			return
		}
		ft := &c.m.Types[ti]
		if tail && !c.tailable(ft) {
			return
		}
		x, ox := c.popReg()
		// The slot of the index keeps the address while the arguments move.
		at := c.slotOff(len(c.st))
		c.maxSt = max(c.maxSt, len(c.st)+1)
		c.indirect(x, c.typeIDs[ti], at)
		if ox {
			c.release(x)
		}
		c.args(ft)
		if tail && !stacked(ft) {
			c.jumpSlot(at, c.saved)
			c.kill()
			return
		}
		if !tail {
			c.keepAcross(false)
		}
		c.callSlot(at)
		if !tail {
			c.keepAcross(true)
		}
		c.result(ft)
		if tail {
			c.returnNow()
		}
	case op == 0x1a: // drop
		if v := c.pop(); v.k == vReg {
			c.release(v.r)
		}
	case op == 0x1b: // select
		cnd, oc := c.popReg()
		y, oy := c.popReg()
		t := c.top().t
		x, ox := c.popReg()
		d := c.dst(t, x, ox, y, oy)
		if t == V128 {
			c.vsel(d.r, cnd, x, y)
		} else {
			c.sel(d.r, cnd, x, y, t)
		}
		if oc {
			c.release(cnd)
		}
		c.done(d, t, x, ox, y, oy)
	case op == 0x20: // local.get
		i := c.u32()
		if int(i) >= len(c.homes) {
			c.fail("unknown local")
			return
		}
		c.push(val{k: vLocal, t: c.homes[i].t, local: i})
	case op == 0x21, op == 0x22: // local.set, local.tee
		i := c.u32()
		if int(i) >= len(c.homes) {
			c.fail("unknown local")
			return
		}
		v := c.pop()
		if v.k == vLocal && v.local == i {
			if op == 0x22 {
				c.push(v)
			}
			return
		}
		c.detach(i)
		h := c.homes[i]
		switch {
		case h.r != noReg:
			c.into(h.r, v, len(c.st))
		case v.k == vReg:
			c.storeSlot(v.r, h.off, h.t)
		default:
			r := tmpReg
			if inF(h.t) {
				r = tmpF
			}
			c.into(r, v, len(c.st))
			c.storeSlot(r, h.off, h.t)
		}
		if op == 0x22 && h.r == noReg {
			// The value stays where it was, and is not loaded again from
			// the frame.
			c.push(v)
			return
		}
		if v.k == vReg {
			c.release(v.r)
		}
		if op == 0x22 {
			c.push(val{k: vLocal, t: h.t, local: i})
		}
	case op == 0x23: // global.get
		i := c.u32()
		if int(i) >= len(c.m.Globals) {
			c.fail("unknown global")
			return
		}
		t := c.m.Globals[i].Type
		r := c.alloc(t)
		c.loadCtx(r, ctxGlobals+int32(i), t)
		c.pushReg(r, t)
	case op == 0x24: // global.set
		i := c.u32()
		if int(i) >= len(c.m.Globals) {
			c.fail("unknown global")
			return
		}
		x, ox := c.popReg()
		c.storeCtx(x, ctxGlobals+int32(i), c.m.Globals[i].Type)
		if ox {
			c.release(x)
		}
	case op >= 0x28 && op <= 0x35: // loads
		off := c.offset()
		t := [...]ValType{I32, I64, F32, F64, I32, I32, I32, I32, I64, I64, I64, I64, I64, I64}[op-0x28]
		a, oa := c.popReg()
		d := c.dst(t, a, oa, noReg, false)
		c.load(op, d.r, a, off)
		c.done(d, t, a, oa, noReg, false)
	case op >= 0x36 && op <= 0x3e: // stores
		off := c.offset()
		x, ox := c.popReg()
		a, oa := c.popReg()
		c.store(op, x, a, off)
		if ox {
			c.release(x)
		}
		if oa {
			c.release(a)
		}
	case op == 0x3f: // memory.size
		c.pc++
		t := c.addrType()
		r := c.alloc(t)
		c.loadCtx(r, ctxMemPages, t)
		c.pushReg(r, t)
	case op == 0x40: // memory.grow: the memory has the size it has
		c.pc++
		t := c.addrType()
		x, ox := c.popReg()
		pages, minus := c.alloc(t), c.alloc(t)
		c.loadCtx(pages, ctxMemPages, t)
		if t == I64 {
			c.movImm(minus, 0xffffffffffffffff)
		} else {
			c.movImm(minus, 0xffffffff)
		}
		cc := c.cmpZero(x, t == I64)
		d := c.dst(t, x, ox, noReg, false)
		c.selCond(d.r, cc, pages, minus, t)
		c.release(pages)
		c.release(minus)
		c.done(d, t, x, ox, noReg, false)
	case op == 0x41: // i32.const
		c.push(val{k: vConst, t: I32, bits: uint64(uint32(c.s64()))})
	case op == 0x42: // i64.const
		c.push(val{k: vConst, t: I64, bits: uint64(c.s64())})
	case op == 0x43 || op == 0x44: // f32.const, f64.const
		r := reader{b: c.body, p: c.pc}
		t, v := r.floatConst(op)
		if r.err != nil {
			c.fail("truncated floating-point constant")
			return
		}
		c.pc = r.p
		c.push(val{k: vConst, t: t, bits: v})
	case op == 0x45, op == 0x50: // eqz
		x, ox := c.popReg()
		cc := c.cmpZero(x, op == 0x50)
		if ox {
			c.release(x)
		}
		c.condition(cc)
	case op >= 0x46 && op <= 0x66: // comparisons
		var cc cond
		if v := c.top(); v.k == vConst && op < 0x5b {
			imm := c.pop().bits
			x, ox := c.popReg()
			var ok bool
			if cc, ok = c.cmpImm(op, x, imm); !ok {
				c.movImm(tmpReg, imm)
				cc = c.cmp(op, x, tmpReg)
			}
			if ox {
				c.release(x)
			}
		} else {
			y, oy := c.popReg()
			x, ox := c.popReg()
			cc = c.cmp(op, x, y)
			if ox {
				c.release(x)
			}
			if oy {
				c.release(y)
			}
		}
		c.condition(cc)
	case op >= 0x67 && op <= 0x69, op >= 0x79 && op <= 0x7b, op >= 0x8b && op <= 0x91, op >= 0x99 && op <= 0x9f, op >= 0xa7 && op <= 0xc4:
		// One operand: counting bits, floating point, conversions.
		v := c.top()
		from := v.t
		to := unaryType(op, from)
		if to == 0 {
			c.fail("unsupported instruction %#x", op)
			return
		}
		switch {
		case op == 0xa7 && v.k == vConst:
			v.bits, v.t = uint64(uint32(v.bits)), I32
			return
		case op == 0xa7 && !cleanI32, op == 0xad && cleanI32:
			// The same bits under another type.
			v.t = to
			return
		}
		x, ox := c.popReg()
		d := c.dst(to, x, ox, noReg, false)
		c.un(op, d.r, x)
		c.done(d, to, x, ox, noReg, false)
	case op >= 0x6a && op <= 0x78, op >= 0x7c && op <= 0x8a, op >= 0x92 && op <= 0x98, op >= 0xa0 && op <= 0xa6:
		var t ValType
		switch {
		case op >= 0xa0:
			t = F64
		case op >= 0x92:
			t = F32
		case op >= 0x7c:
			t = I64
		default:
			t = I32
		}
		if v := c.top(); v.k == vConst && (t == I32 || t == I64) {
			imm := c.pop().bits
			x, ox := c.popReg()
			d := c.dst(t, x, ox, noReg, false)
			if !c.binImm(op, d.r, x, imm) {
				c.movImm(tmpReg, imm)
				c.bin(op, d.r, x, tmpReg)
			}
			c.done(d, t, x, ox, noReg, false)
			return
		}
		y, oy := c.popReg()
		x, ox := c.popReg()
		d := c.dst(t, x, ox, y, oy)
		c.bin(op, d.r, x, y)
		c.done(d, t, x, ox, y, oy)
	case op == 0xfc:
		sub := c.u32()
		switch sub {
		case 10, 11: // memory.copy, memory.fill
			c.pc += 12 - int(sub)
			t := &bulkTypes[sub-10]
			if c.mem64 {
				t = &bulkTypes64[sub-10]
			}
			c.args(t)
			c.calls = append(c.calls, callFix{c.call(), stubCopy - int(sub-10)})
		case 8: // memory.init
			segment := c.u32()
			c.pc++
			c.own(ownInit, uint64(segment))
		case 9: // data.drop
			c.own(ownDrop, uint64(c.u32()))
		default:
			c.fail("unsupported instruction fc %d", sub)
		}
	case op == 0xfd:
		c.vector(c.u32())
	case op == 0xfe:
		c.atomic(c.u32())
	default:
		c.fail("unsupported instruction %#x", op)
	}
}

// atomic compiles an instruction of the threads proposal: an access that
// is atomic, a wait for another thread or what ends one. An access is not
// checked for its alignment: a module whose accesses are not aligned as
// they must be is wrong, and it may fault or not be atomic.
func (c *compiler) atomic(sub uint32) {
	if !c.m.Mems[0].Shared {
		c.fail("atomic instruction, and the memory is not shared")
		return
	}
	switch {
	case sub == 3: // atomic.fence
		c.pc++
		c.fence()
		return
	case sub <= 2: // memory.atomic.notify, wait32, wait64
		c.own([...]int{ownNotify, ownWait32, ownWait64}[sub], c.offset())
		return
	case sub < 0x10 || sub > 0x4e:
		c.fail("unsupported instruction fe %d", sub)
		return
	}
	off := c.offset()
	kind, form := (sub-0x10)/7, (sub-0x10)%7
	t := [...]ValType{I32, I64, I32, I32, I64, I64, I64}[form]
	width := [...]int{4, 8, 1, 2, 1, 2, 4}[form]
	if kind == 0 {
		a, oa := c.popReg()
		d := c.dst(t, a, oa, noReg, false)
		c.atomicLoad(width, d.r, a, off)
		c.done(d, t, a, oa, noReg, false)
		return
	}
	// What the access stores, and for a compare and exchange before it
	// what it expects; then the address.
	var r [3]reg
	var owned [3]bool
	n := 2
	if kind == 8 {
		n = 3
	}
	for i := range n {
		r[i], owned[i] = c.popReg()
	}
	a := r[n-1]
	s := noReg
	if atomicScratch {
		s = c.alloc(I64)
	}
	d := noReg
	switch kind {
	case 1:
		c.atomicStore(width, r[0], a, s, off)
	case 8:
		d = c.alloc(t)
		c.cmpxchg(width, d, a, r[1], r[0], s, off)
	default:
		d = c.alloc(t)
		c.rmw(int(kind)-2, width, d, a, r[0], s, off)
	}
	if s != noReg {
		c.release(s)
	}
	for i := range n {
		if owned[i] {
			c.release(r[i])
		}
	}
	if d != noReg {
		c.pushReg(d, t)
	}
}

// What memory.copy(to, from, n) and memory.fill(to, byte, n) take, by the
// width of an address.
var (
	bulkTypes   = [2]FuncType{{Params: []ValType{I32, I32, I32}}, {Params: []ValType{I32, I32, I32}}}
	bulkTypes64 = [2]FuncType{{Params: []ValType{I64, I64, I64}}, {Params: []ValType{I64, I32, I64}}}
)

// unaryType is the type of the result of a one-operand instruction, or 0.
func unaryType(op byte, from ValType) ValType {
	switch {
	case op >= 0x67 && op <= 0x69, op == 0xc0, op == 0xc1, op == 0xa7, op == 0xbc:
		return I32
	case op >= 0x79 && op <= 0x7b, op >= 0xc2 && op <= 0xc4, op == 0xac, op == 0xad, op == 0xbd:
		return I64
	case op == 0x8b, op == 0x8c, op == 0x91, op == 0xb6, op == 0xbe:
		return F32
	case op == 0x99, op == 0x9a, op == 0x9f, op == 0xbb, op == 0xbf:
		return F64
	}
	return 0
}

// condition takes a comparison's outcome: the branch that follows uses it
// as it is, anything else gets it as a number.
func (c *compiler) condition(cc cond) {
	if c.pc < len(c.body) {
		switch c.body[c.pc] {
		case 0x0d:
			c.pc++
			c.branch(c.u32(), cc)
			return
		case 0x04:
			c.pc++
			c.open(c.blockType(), cc^1)
			return
		case 0x1b: // select on the outcome: no 0 or 1 in between
			c.pc++
			y, oy := c.popReg()
			t := c.top().t
			x, ox := c.popReg()
			d := c.dst(t, x, ox, y, oy)
			c.selCond(d.r, cc, x, y, t)
			c.done(d, t, x, ox, y, oy)
			return
		}
	}
	r := c.alloc(I32)
	c.set(cc, r)
	c.pushReg(r, I32)
}

// open starts an if whose first part is skipped on cc.
func (c *compiler) open(t ValType, cc cond) {
	c.flush(len(c.st))
	c.labels = append(c.labels, label{kind: lIf, height: len(c.st), result: t, elseAt: c.jcc(cc)})
}

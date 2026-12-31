package wasm

// The runtime of translated code is a WebAssembly module of its own, one
// for each guest architecture (Runtime). It
// imports the kernel's memory (memory 0), a memory of its own (memory 1)
// and the table that holds the blocks' functions, and exports:
//
//	run(cpu, regs i32) i32    cpu_run as far as translated code goes: an
//	                          event of kw_run, or for the host to go on
//	                          from the pc in the registers (JIT.Miss) one
//	                          of runMiss, runStep, runShort and runPage
//	fill(va i64, size, access i32) i32
//	                          puts the page of an access (Load, Store,
//	                          Modify or Peek) in the table, if the page
//	                          tables allow it and it is in one page; with
//	                          Cross, of one that may cross into the next,
//	                          and gives the kernel's address of its bytes,
//	                          or of a copy of them (LookupCross)
//	jcput(lo, hi, index i32)  the block of pc lo|hi<<32 is at index
//	xput(lo, hi, page i32)    code may run from guest page lo|hi<<32, which
//	                          is page of the kernel's memory, whose blocks
//	                          are good
//	xclear()                  forgets those
//	bput(key, index i32)      the block at key (hp<<12 | off) is at index
//	phash(page, lo, hi, good i32)
//	                          the page's blocks are good while it hashes to
//	                          lo|hi<<32 (PageHash), or not
//	phclear()                 forgets those
//	flush(lo, hi, endLo, endHi i32)
//	                          forgets the mappings of [start, end)
//	protect(page i32)         stores to the page of the kernel's memory go
//	                          to the host: blocks were made from it
//	unprotect(page i32)
//	clear()                   clears the exclusive monitor
//	reset()                   forgets everything
//
// Its memory has the budget, the address space that the tables are for,
// the table of pages, the jump cache and a bit for each page of the
// kernel's memory that blocks were made from.
// The parts of struct kw_cpu (kw_emu.h) that the runtime uses, and the
// events of kw_run that it reports.
const (
	cpuPhysBase = 0
	cpuPGD      = 8
	cpuIRQ      = 16
	cpuBudget   = 24
	cpuICount   = 32
	cpuEvent    = 40
	cpuEvAcc    = 44
	cpuEvAddr   = 48
	cpuEvBytes  = 24

	evBudget    = 0
	evSyscall   = 1
	evFault     = 2
	evInterrupt = 6
)

// The bits of a page table entry, as Linux's arch/wasm has them, and what
// an access needs of them.
const (
	pteV = 1 << iota
	pteR
	pteW
	pteX
	pteU
	pteG
	pteA
	pteD

	accRead  = 0
	accWrite = 1
	accExec  = 2
)

var accessPerms = [3]uint64{
	accRead:  pteV | pteU | pteA | pteR,
	accWrite: pteV | pteU | pteA | pteR | pteW | pteD,
	accExec:  pteV | pteU | pteA | pteX,
}

// What translated code uses of the runtime's memory (memory 1): the budget
// (i64, instructions left) and the exclusive monitor (i64), and the results
// that a block's function returns.
const (
	BudgetAt  = wjBudget
	MonitorAt = wjExcl

	ResultContinue = wbContinue // the next pc is in the registers
	ResultHost     = wbHost     // the host is to run the instruction at the pc
	ResultSyscall  = wbSyscall  // after a system call, with the pc after it
	ResultShort    = wbShort    // at the block's start: less budget than it has
)

// Results of a block's function.
const (
	wbContinue = 0
	wbHost     = 1
	wbSyscall  = 2
	wbShort    = 3
	wbPage     = 4 // at the block's start: the page after its own is not known (onto)
)

const (
	wjBudget = 0  // i64: instructions left
	wjPhys   = 8  // i64: struct kw_cpu's physical base that the tables are for
	wjPGD    = 16 // i64: and its page tables
	wjExcl   = 24 // i64: the exclusive monitor (exclKey), or all ones
	// What run leaves for the host when it returns runMiss or runPage:
	// the page of the kernel's memory that has the code at the pc, or -1
	// if the page tables give none (i32); and how often the address
	// space changed (i32).
	wjMissHP = 32
	wjSpaces = 36
	// The architecture's constants (ISA.Data), up to 2 KiB.
	DataAt = 1024
	// A page fault that fill found, for run to report: its address
	// (i64), its access (i32), and whether there is one (i32).
	wjFaultVA  = 40
	wjFaultAcc = 48
	wjFault    = 52
	// The registers that run was given (i32), and of an access that
	// crosses into the next page (LookupCross): the kernel's address of
	// its copy in them, 0 while they have none; then the kernel's
	// addresses of its parts and their sizes, and whether the copy is
	// to go to them (Uncross) (i32 each); and what the copy took the
	// place of, which run puts back before it returns.
	wjRegs     = 56
	wjCrossAt  = 60
	wjCrossH1  = 64
	wjCrossH2  = 68
	wjCrossK   = 72
	wjCrossN   = 76
	wjCrossOut = 80
	// How many places of the table of pages, of the jump cache and of the
	// pages that code ran from are in their logs (i32 each).
	wjTLBUsed   = 84
	wjJCUsed    = 88
	wjXUsed     = 92
	wjCrossSave = 128

	// A page's entry: the guest page for reads (i64) and for writes
	// (i64), and what to add to a guest address of it for the kernel's
	// (i32).
	wjTLB     = 4096
	wjTLBBits = 13
	wjTLBN    = 1 << wjTLBBits

	// The jump cache: a pc (i64) and its block's index in the table (i32).
	wjJC     = wjTLB + wjTLBN*32
	wjJCBits = 14
	wjJCN    = 1 << wjJCBits

	wjCode = wjJC + wjJCN*16

	// The guest pages that code ran from since they were flushed, with
	// their pages of the kernel's memory, whose blocks were compared with
	// their contents then: a guest page (i64) and the page (i32).
	wjX     = wjCode + (1<<20)/8
	wjXBits = 12
	wjXN    = 1 << wjXBits

	// The blocks that the host made, by their page of the kernel's memory
	// and their offset in it (hp<<12 | off, i32), with their indices in
	// the table (i32), or -1 for a block that the host runs. Open
	// addressing; a key of -1 is a place that was never used.
	wjBH     = wjX + wjXN*16
	wjBHBits = 16
	wjBHN    = 1 << wjBHBits

	// The pages whose blocks the host found good, by their number in the
	// kernel's memory (i32, -1 where none was ever put), with whether
	// they still are (i32) and the hash of their contents then (i64,
	// PageHash): a page that still has them is good again after a flush
	// without the host's looking at it.
	wjPH     = wjBH + wjBHN*8
	wjPHBits = 13
	wjPHN    = 1 << wjPHBits

	// The places of the table of pages, of the jump cache and of the pages
	// that code ran from that were filled since the table was last cleared
	// (i32, the offset in the table): to clear one is to clear those, where
	// all of the three would be 576 KiB at each switch to another address
	// space. One more than a log has room for says that it is not whole,
	// and that all of the table is to be cleared.
	wjTLBLog  = wjPH + wjPHN*16
	wjTLBLogN = 1024
	wjJCLog   = wjTLBLog + wjTLBLogN*4
	wjJCLogN  = 1024
	wjXLog    = wjJCLog + wjJCLogN*4
	wjXLogN   = 256

	wjBytes = wjXLog + wjXLogN*4

	// What run returns for the host to go on: no block in the jump
	// cache, a block's instruction that translated code could not run,
	// a block that is longer than what is left of the budget, and one
	// that goes on into a page that the runtime does not have after its
	// own.
	runMiss  = -1
	runStep  = -1 - wbHost
	runShort = -1 - wbShort
	runPage  = -1 - wbPage

	// Pages is the size of the runtime's memory in pages of 64 KiB.
	Pages = (wjBytes + 0xffff) >> 16
)

// rfn is a function of the runtime being written.
type rfn struct {
	Code
	params int
	locals []byte
}

func (f *rfn) local(t byte) uint32 {
	f.locals = append(f.locals, t)
	return uint32(f.params + len(f.locals) - 1)
}

// logged is a table whose filled places have a log.
type logged struct {
	at, size  int32  // the table, and its size
	used, log uint32 // the log's length and its places
	n         int32  // how many it has room for
	keys      []uint32
}

var (
	tlbTable = logged{wjTLB, wjTLBN * 32, wjTLBUsed, wjTLBLog, wjTLBLogN, []uint32{0, 8}}
	jcTable  = logged{wjJC, wjJCN * 16, wjJCUsed, wjJCLog, wjJCLogN, []uint32{0}}
	xTable   = logged{wjX, wjXN * 16, wjXUsed, wjXLog, wjXLogN, []uint32{0}}
)

// fills emits the log's entry of the place in the local e, which is about to
// be filled. A place that has a key is in the log already.
func (t *logged) fills(f *rfn, e uint32) {
	n := f.local(I32)
	f.LocalGet(e)
	f.Mem(I64Load, 1, 3, uint32(t.at))
	f.I64Const(-1)
	f.Op(I64Eq)
	f.If(Void)
	f.I32Const(0)
	f.Mem(I32Load, 1, 2, t.used)
	f.LocalTee(n)
	f.I32Const(t.n)
	f.Op(I32LeU)
	f.If(Void)
	f.LocalGet(n)
	f.I32Const(t.n)
	f.Op(I32LtU)
	f.If(Void)
	f.LocalGet(n)
	f.I32Const(2)
	f.Op(I32Shl)
	f.LocalGet(e)
	f.Mem(I32Store, 1, 2, t.log)
	f.End()
	f.I32Const(0)
	f.LocalGet(n)
	f.I32Const(1)
	f.Op(I32Add)
	f.Mem(I32Store, 1, 2, t.used)
	f.End()
	f.End()
}

// clear is a function that empties the table.
func (t *logged) clear() *rfn {
	f := &rfn{}
	n, e := f.local(I32), f.local(I32)
	f.I32Const(0)
	f.Mem(I32Load, 1, 2, t.used)
	f.LocalTee(n)
	f.I32Const(t.n)
	f.Op(I32GtU)
	f.If(Void)
	f.I32Const(t.at)
	f.I32Const(-1)
	f.I32Const(t.size)
	f.MemoryFill(1)
	f.Else()
	f.LocalGet(n)
	f.If(Void)
	f.Loop(Void)
	f.LocalGet(n)
	f.I32Const(1)
	f.Op(I32Sub)
	f.LocalTee(n)
	f.I32Const(2)
	f.Op(I32Shl)
	f.Mem(I32Load, 1, 2, t.log)
	f.LocalSet(e)
	for _, k := range t.keys {
		f.LocalGet(e)
		f.I64Const(-1)
		f.Mem(I64Store, 1, 3, uint32(t.at)+k)
	}
	f.LocalGet(n)
	f.BrIf(0)
	f.End()
	f.End()
	f.End()
	f.I32Const(0)
	f.I32Const(0)
	f.Mem(I32Store, 1, 2, t.used)
	f.End()
	return f
}

// Runtime returns the runtime module for a guest whose registers have the pc
// at pc. With guard not negative, code runs only while the 32 bits at guard
// in the registers are zero; otherwise run leaves it to the host. With
// align 4, a pc that is not a multiple of four is the host's.
// data is the architecture's constants, which the runtime's memory has at
// DataAt.
func Runtime(pc uint32, guard int32, align uint64, data []byte) []byte {
	var m Module
	tFill := m.Type([]byte{I64, I32, I32}, []byte{I32})
	tVoid := m.Type(nil, nil)
	tRun := m.Type([]byte{I32, I32}, []byte{I32})
	tBlock := m.Type([]byte{I32, I64}, []byte{I32})
	tJC := m.Type([]byte{I32, I32, I32}, nil)
	tFlush := m.Type([]byte{I32, I32, I32, I32}, nil)
	tPage := m.Type([]byte{I32}, nil)
	m.ImportMemory("env", "memory", 0)
	m.ImportMemory("env", "jit", Pages)
	m.ImportTable("env", "table", 0)

	// Function indices, in the order they are added.
	const (
		fTLBClear = iota
		fJCClear
		fXClear
		fWalk
		fFill
		fRun
		fJCPut
		fFlush
		fProtect
		fUnprotect
		fReset
		fXPut
		fClear
		fBPut
		fPageHash
		fPCheck
		fPHash
		fPHClear
		fCross
	)

	clearFn := func(at, n int32) *rfn {
		f := &rfn{}
		f.I32Const(at)
		f.I32Const(-1)
		f.I32Const(n)
		f.MemoryFill(1)
		f.End()
		return f
	}
	add := func(typ uint32, f *rfn, name string) {
		i := m.Func(typ, f.locals, &f.Code)
		if name != "" {
			m.Export(name, KindFunc, i)
		}
	}
	add(tVoid, tlbTable.clear(), "tlbclear")
	add(tVoid, jcTable.clear(), "jcclear")
	add(tVoid, xTable.clear(), "xclear")
	add(m.Type([]byte{I64, I64}, []byte{I64}), rtWalk(), "")
	add(tFill, rtFill(fWalk, fCross), "fill")
	add(tRun, rtRun(tBlock, fTLBClear, fJCClear, fXClear, fWalk, fPCheck, pc, guard, align), "run")
	add(tJC, rtJCPut(), "jcput")
	add(tFlush, rtFlush(fTLBClear, fJCClear, fXClear), "flush")
	add(tPage, rtProtect(true, fTLBClear), "protect")
	add(tPage, rtProtect(false, fTLBClear), "unprotect")
	reset := &rfn{}
	for _, t := range []logged{tlbTable, jcTable, xTable} {
		reset.I32Const(0)
		reset.I32Const(t.n + 1)
		reset.Mem(I32Store, 1, 2, t.used)
	}
	reset.Call(fTLBClear)
	reset.Call(fJCClear)
	reset.Call(fXClear)
	reset.I32Const(wjBH)
	reset.I32Const(-1)
	reset.I32Const(wjBHN * 8)
	reset.MemoryFill(1)
	reset.I32Const(wjPH)
	reset.I32Const(-1)
	reset.I32Const(wjPHN * 16)
	reset.MemoryFill(1)
	reset.I32Const(wjCode)
	reset.I32Const(0)
	reset.I32Const((1 << 20) / 8)
	reset.MemoryFill(1)
	for _, at := range []int32{wjPhys, wjPGD, wjExcl} {
		reset.I32Const(0)
		reset.I64Const(-1)
		reset.Mem(I64Store, 1, 3, uint32(at))
	}
	reset.I32Const(0)
	reset.I32Const(0)
	reset.Mem(I32Store, 1, 2, wjFault)
	reset.End()
	add(tVoid, reset, "reset")
	add(tJC, rtXPut(), "xput")
	clear := &rfn{}
	clear.I32Const(0)
	clear.I64Const(-1)
	clear.Mem(I64Store, 1, 3, wjExcl)
	clear.End()
	add(tVoid, clear, "clear")
	add(m.Type([]byte{I32, I32}, nil), rtBPut(), "bput")
	add(m.Type([]byte{I32}, []byte{I64}), rtPageHash(), "")
	add(m.Type([]byte{I32}, []byte{I32}), rtPCheck(fPageHash), "")
	add(m.Type([]byte{I32, I32, I32, I32}, nil), rtPHash(), "phash")
	add(tVoid, clearFn(wjPH, wjPHN*16), "phclear")
	add(tFill, rtCross(fFill), "")
	if len(data) > 2048 {
		panic("wasm: more than 2 KiB of constants")
	}
	if len(data) > 0 {
		m.Data(1, DataAt, data)
	}
	return m.Bytes()
}

// PageHash is the hash of a page's contents that the runtime compares,
// for the host to give it (phash).
func PageHash(page []byte) uint64 {
	h := uint64(pageHashSeed)
	for i := 0; i < 4096; i += 8 {
		h = (h ^ le.Uint64(page[i:])) * pageHashMul
		h ^= h >> 29
	}
	return h
}

const (
	pageHashSeed = 0x243f6a8885a308d3
	pageHashMul  = 0x9e3779b97f4a7c15
)

func phSlot(f *rfn, hp uint32) {
	f.LocalGet(hp)
	f.I32Const(-1640531535)
	f.Op(I32Mul)
	f.I32Const(32 - wjPHBits)
	f.Op(I32ShrU)
	f.I32Const(4)
	f.Op(I32Shl)
}

// rtPageHash is pagehash(hp i32) i64: PageHash of page hp of the kernel's
// memory.
func rtPageHash() *rfn {
	f := &rfn{params: 1}
	at, end, h := f.local(I32), f.local(I32), f.local(I64)
	f.LocalGet(0)
	f.I32Const(12)
	f.Op(I32Shl)
	f.LocalTee(at)
	f.I32Const(4096)
	f.Op(I32Add)
	f.LocalSet(end)
	f.I64Const(pageHashSeed)
	f.LocalSet(h)
	f.Loop(Void)
	f.LocalGet(h)
	f.LocalGet(at)
	f.Mem(I64Load, 0, 3, 0)
	f.Op(I64Xor)
	f.I64Const(bitsOf(pageHashMul))
	f.Op(I64Mul)
	f.LocalTee(h)
	f.LocalGet(h)
	f.I64Const(29)
	f.Op(I64ShrU, I64Xor)
	f.LocalSet(h)
	f.LocalGet(at)
	f.I32Const(8)
	f.Op(I32Add)
	f.LocalTee(at)
	f.LocalGet(end)
	f.Op(I32LtU)
	f.BrIf(0)
	f.End()
	f.LocalGet(h)
	f.End()
	return f
}

func bitsOf(v uint64) int64 { return int64(v) }

// rtPCheck is pcheck(hp i32) i32: whether the host found the blocks of page
// hp good, and the page has the contents it had then.
func rtPCheck(fPageHash uint32) *rfn {
	f := &rfn{params: 1}
	at := f.local(I32)
	phSlot(f, 0)
	f.LocalSet(at)
	f.Loop(Void)
	f.LocalGet(at)
	f.Mem(I32Load, 1, 2, wjPH)
	f.I32Const(-1)
	f.Op(I32Eq)
	f.If(Void)
	f.I32Const(0)
	f.Return()
	f.End()
	f.LocalGet(at)
	f.Mem(I32Load, 1, 2, wjPH)
	f.LocalGet(0)
	f.Op(I32Ne)
	f.If(Void)
	f.LocalGet(at)
	f.I32Const(16)
	f.Op(I32Add)
	f.I32Const(wjPHN*16 - 1)
	f.Op(I32And)
	f.LocalSet(at)
	f.Br(1)
	f.End()
	f.End()
	f.LocalGet(at)
	f.Mem(I32Load, 1, 2, wjPH+4)
	f.If(I32)
	f.LocalGet(0)
	f.Call(fPageHash)
	f.LocalGet(at)
	f.Mem(I64Load, 1, 3, wjPH+8)
	f.Op(I64Eq)
	f.Else()
	f.I32Const(0)
	f.End()
	f.End()
	return f
}

// rtPHash is phash(hp, lo, hi, good i32).
func rtPHash() *rfn {
	f := &rfn{params: 4}
	at := f.local(I32)
	phSlot(f, 0)
	f.LocalSet(at)
	f.Loop(Void)
	f.LocalGet(at)
	f.Mem(I32Load, 1, 2, wjPH)
	f.LocalGet(0)
	f.Op(I32Ne)
	f.LocalGet(at)
	f.Mem(I32Load, 1, 2, wjPH)
	f.I32Const(-1)
	f.Op(I32Ne, I32And)
	f.If(Void)
	f.LocalGet(at)
	f.I32Const(16)
	f.Op(I32Add)
	f.I32Const(wjPHN*16 - 1)
	f.Op(I32And)
	f.LocalSet(at)
	f.Br(1)
	f.End()
	f.End()
	f.LocalGet(at)
	f.LocalGet(0)
	f.Mem(I32Store, 1, 2, wjPH)
	f.LocalGet(at)
	f.LocalGet(3)
	f.Mem(I32Store, 1, 2, wjPH+4)
	f.LocalGet(at)
	f.LocalGet(1)
	f.Op(I64ExtendI32U)
	f.LocalGet(2)
	f.Op(I64ExtendI32U)
	f.I64Const(32)
	f.Op(I64Shl, I64Or)
	f.Mem(I64Store, 1, 3, wjPH+8)
	f.End()
	return f
}

// bhSlot pushes the first place of key (in local k) in the block hash, as
// an offset from wjBH.
func bhSlot(f *rfn, k uint32) {
	f.LocalGet(k)
	f.I32Const(-1640531535) // 0x9e3779b1
	f.Op(I32Mul)
	f.I32Const(32 - wjBHBits)
	f.Op(I32ShrU)
	f.I32Const(3)
	f.Op(I32Shl)
}

func rtBPut() *rfn {
	f := &rfn{params: 2}
	at := f.local(I32)
	bhSlot(f, 0)
	f.LocalSet(at)
	f.Loop(Void)
	f.LocalGet(at)
	f.Mem(I32Load, 1, 2, wjBH)
	f.LocalGet(0)
	f.Op(I32Ne)
	f.LocalGet(at)
	f.Mem(I32Load, 1, 2, wjBH)
	f.I32Const(-1)
	f.Op(I32Ne, I32And)
	f.If(Void)
	f.LocalGet(at)
	f.I32Const(8)
	f.Op(I32Add)
	f.I32Const(wjBHN*8 - 1)
	f.Op(I32And)
	f.LocalSet(at)
	f.Br(1)
	f.End()
	f.End()
	f.LocalGet(at)
	f.LocalGet(0)
	f.Mem(I32Store, 1, 2, wjBH)
	f.LocalGet(at)
	f.LocalGet(1)
	f.Mem(I32Store, 1, 2, wjBH+4)
	f.End()
	return f
}

func rtXPut() *rfn {
	f := &rfn{params: 3}
	vpn, x := f.local(I64), f.local(I32)
	f.LocalGet(0)
	f.Op(I64ExtendI32U)
	f.LocalGet(1)
	f.Op(I64ExtendI32U)
	f.I64Const(32)
	f.Op(I64Shl, I64Or)
	f.I64Const(12)
	f.Op(I64ShrU)
	f.LocalTee(vpn)
	f.Op(I32WrapI64)
	f.I32Const(wjXN - 1)
	f.Op(I32And)
	f.I32Const(4)
	f.Op(I32Shl)
	f.LocalSet(x)
	xTable.fills(f, x)
	f.LocalGet(x)
	f.LocalGet(vpn)
	f.Mem(I64Store, 1, 3, wjX)
	f.LocalGet(x)
	f.LocalGet(2)
	f.Mem(I32Store, 1, 2, wjX+8)
	f.End()
	return f
}

// rtWalk is walk(va, need i64) i64: the address in the kernel's memory of
// the page of guest address va, if the page tables allow an access that
// needs need of it; otherwise -1.
func rtWalk() *rfn {
	f := &rfn{params: 2}
	const va, need = 0, 1
	table, level, at, pte := f.local(I64), f.local(I32), f.local(I64), f.local(I64)
	ppn, host, phys, top := f.local(I64), f.local(I64), f.local(I64), f.local(I64)
	// An address that user code can have.
	f.LocalGet(va)
	f.I64Const(48)
	f.Op(I64ShrU)
	f.I64Const(0)
	f.Op(I64Ne)
	f.If(Void)
	f.I64Const(-1)
	f.Return()
	f.End()
	f.I32Const(0)
	f.Mem(I64Load, 1, 3, wjPhys)
	f.LocalSet(phys)
	f.I32Const(0)
	f.Mem(I64Load, 1, 3, wjPGD)
	f.LocalSet(table)
	f.MemorySize(0)
	f.Op(I64ExtendI32U)
	f.I64Const(16)
	f.Op(I64Shl)
	f.LocalSet(top)
	f.I32Const(3)
	f.LocalSet(level)

	f.Block(Void) // fail
	f.Loop(Void)  // walk
	f.LocalGet(phys)
	f.LocalGet(table)
	f.Op(I64Add)
	f.LocalGet(va)
	f.LocalGet(level)
	f.I32Const(9)
	f.Op(I32Mul)
	f.I32Const(12)
	f.Op(I32Add, I64ExtendI32U, I64ShrU)
	f.I64Const(511)
	f.Op(I64And)
	f.I64Const(3)
	f.Op(I64Shl, I64Add)
	f.LocalTee(at)
	f.LocalGet(phys)
	f.Op(I64LtU)
	f.BrIf(1)
	f.LocalGet(at)
	f.LocalGet(top)
	f.I64Const(8)
	f.Op(I64Sub, I64GtU)
	f.BrIf(1)
	f.LocalGet(at)
	f.Op(I32WrapI64)
	f.Mem(I64Load, 0, 3, 0)
	f.LocalTee(pte)
	f.I64Const(pteV)
	f.Op(I64And, I64Eqz)
	f.BrIf(1)
	f.LocalGet(pte)
	f.I64Const(10)
	f.Op(I64ShrU)
	f.I64Const(1<<44 - 1)
	f.Op(I64And)
	f.LocalSet(ppn)
	f.LocalGet(level)
	f.If(Void)
	f.LocalGet(pte)
	f.I64Const(pteR | pteW | pteX)
	f.Op(I64And)
	f.I64Const(0)
	f.Op(I64Ne)
	f.BrIf(2)
	f.LocalGet(ppn)
	f.I64Const(12)
	f.Op(I64Shl)
	f.LocalSet(table)
	f.LocalGet(level)
	f.I32Const(1)
	f.Op(I32Sub)
	f.LocalSet(level)
	f.Br(1)
	f.End()
	f.End() // walk

	// The page: in the kernel's memory, allowing the access.
	f.LocalGet(phys)
	f.LocalGet(ppn)
	f.I64Const(12)
	f.Op(I64Shl, I64Add)
	f.LocalTee(host)
	f.LocalGet(top)
	f.I64Const(4096)
	f.Op(I64Sub, I64GtU)
	f.BrIf(0)
	f.LocalGet(pte)
	f.LocalGet(need)
	f.Op(I64And)
	f.LocalGet(need)
	f.Op(I64Ne)
	f.BrIf(0)
	f.LocalGet(pte)
	f.I64Const(pteR | pteW)
	f.Op(I64And)
	f.I64Const(pteW)
	f.Op(I64Eq)
	f.BrIf(0)
	f.LocalGet(host)
	f.Return()
	f.End() // fail
	f.I64Const(-1)
	f.End()
	return f
}

func rtFill(fWalk, fCross uint32) *rfn {
	f := &rfn{params: 3}
	const va, size, access = 0, 1, 2
	need, e, host, pva, write := f.local(I64), f.local(I32), f.local(I64), f.local(I64), f.local(I32)
	fail := func() { f.I32Const(0); f.Return() }
	// An access that crosses into the next page is cross's.
	f.LocalGet(access)
	f.I32Const(Cross)
	f.Op(I32GeU)
	f.If(Void)
	f.LocalGet(va)
	f.LocalGet(size)
	f.LocalGet(access)
	f.Call(fCross)
	f.Return()
	f.End()
	// write: the access is a Store or a Modify.
	f.LocalGet(access)
	f.I32Const(Store)
	f.Op(I32Sub)
	f.I32Const(Modify - Store + 1)
	f.Op(I32LtU)
	f.LocalSet(write)
	// One page.
	f.LocalGet(va)
	f.Op(I32WrapI64)
	f.I32Const(0xfff)
	f.Op(I32And)
	f.LocalGet(size)
	f.Op(I32Add)
	f.I32Const(4096)
	f.Op(I32GtU)
	f.If(Void)
	fail()
	f.End()
	f.I64Const(int64(accessPerms[accWrite]))
	f.I64Const(int64(accessPerms[accRead]))
	f.LocalGet(write)
	f.Select()
	f.LocalSet(need)
	f.LocalGet(va)
	f.LocalGet(need)
	f.Call(fWalk)
	f.LocalTee(host)
	f.I64Const(-1)
	f.Op(I64Eq)
	f.If(Void)
	// A page fault, which run reports as the interpreter would: for a
	// load or a store of an address in the lower half.
	f.LocalGet(access)
	f.I32Const(Modify)
	f.Op(I32LtU)
	f.LocalGet(va)
	f.I64Const(48)
	f.Op(I64ShrU, I64Eqz, I32And)
	f.If(Void)
	f.I32Const(0)
	f.LocalGet(va)
	f.Mem(I64Store, 1, 3, wjFaultVA)
	f.I32Const(0)
	f.LocalGet(access)
	f.Mem(I32Store, 1, 2, wjFaultAcc)
	f.I32Const(0)
	f.I32Const(1)
	f.Mem(I32Store, 1, 2, wjFault)
	f.End()
	fail()
	f.End()

	f.Block(Void) // fail
	// A store to a page that blocks were made from is the host's.
	f.LocalGet(write)
	f.If(Void)
	f.LocalGet(host)
	f.I64Const(15)
	f.Op(I64ShrU, I32WrapI64)
	f.Mem(I32Load8U, 1, 0, wjCode)
	f.LocalGet(host)
	f.I64Const(12)
	f.Op(I64ShrU, I32WrapI64)
	f.I32Const(7)
	f.Op(I32And, I32ShrU)
	f.I32Const(1)
	f.Op(I32And)
	f.BrIf(1)
	f.End()

	// The entry.
	f.LocalGet(va)
	f.I64Const(12)
	f.Op(I64ShrU, I32WrapI64)
	f.I32Const(wjTLBN - 1)
	f.Op(I32And)
	f.I32Const(5)
	f.Op(I32Shl)
	f.LocalSet(e)
	f.LocalGet(va)
	f.I64Const(-4096)
	f.Op(I64And)
	f.LocalSet(pva)
	f.LocalGet(e)
	f.Mem(I64Load, 1, 3, wjTLB)
	f.LocalGet(pva)
	f.Op(I64Ne)
	f.If(Void)
	tlbTable.fills(f, e)
	f.LocalGet(e)
	f.LocalGet(pva)
	f.Mem(I64Store, 1, 3, wjTLB)
	f.LocalGet(e)
	f.I64Const(-1)
	f.Mem(I64Store, 1, 3, wjTLB+8)
	f.End()
	f.LocalGet(e)
	f.LocalGet(host)
	f.Op(I32WrapI64)
	f.LocalGet(pva)
	f.Op(I32WrapI64, I32Sub)
	f.Mem(I32Store, 1, 2, wjTLB+16)
	f.LocalGet(write)
	f.If(Void)
	f.LocalGet(e)
	f.LocalGet(pva)
	f.Mem(I64Store, 1, 3, wjTLB+8)
	f.End()
	f.I32Const(1)
	f.Return()
	f.End() // fail
	f.I32Const(0)
	f.End()
	return f
}

// rtCross is fill of an access that may cross into the next page
// (LookupCross), and of the end of one that writes (Uncross).
func rtCross(fFill uint32) *rfn {
	f := &rfn{params: 3}
	const va, off, access = 0, 1, 2
	n, kind, write, k, e := f.local(I32), f.local(I32), f.local(I32), f.local(I32), f.local(I32)
	h1, h, at, p := f.local(I32), f.local(I32), f.local(I32), f.local(I64)
	get := func(at uint32) { f.I32Const(0); f.Mem(I32Load, 1, 2, at) }
	put := func(at uint32, v func()) { f.I32Const(0); v(); f.Mem(I32Store, 1, 2, at) }
	// The end of one that writes: the copy to both pages, if it crossed.
	f.LocalGet(access)
	f.I32Const(uncross)
	f.Op(I32Eq)
	f.If(Void)
	get(wjCrossOut)
	f.If(Void)
	get(wjCrossH1)
	get(wjCrossAt)
	get(wjCrossK)
	f.MemoryCopy(0, 0)
	get(wjCrossH2)
	get(wjCrossAt)
	get(wjCrossK)
	f.Op(I32Add)
	get(wjCrossN)
	get(wjCrossK)
	f.Op(I32Sub)
	f.MemoryCopy(0, 0)
	put(wjCrossOut, func() { f.I32Const(0) })
	f.End()
	f.I32Const(0)
	f.Return()
	f.End()
	f.LocalGet(access)
	f.I32Const(4)
	f.Op(I32ShrU)
	f.LocalSet(n)
	f.LocalGet(access)
	f.I32Const(3)
	f.Op(I32And)
	f.LocalTee(kind)
	f.I32Const(Store)
	f.Op(I32Sub)
	f.I32Const(Modify - Store + 1)
	f.Op(I32LtU)
	f.LocalSet(write)
	// The page of va, and of an access that crosses into the next, then
	// that: from the table, or put there by fill, which has the first
	// fault for run to report, as the interpreter does, where the access
	// is not one whose faults are the interpreter's.
	f.LocalGet(va)
	f.LocalSet(p)
	f.Loop(Void)
	f.LocalGet(h)
	f.LocalSet(h1)
	f.LocalGet(p)
	f.I64Const(12)
	f.Op(I64ShrU, I32WrapI64)
	f.I32Const(wjTLBN - 1)
	f.Op(I32And)
	f.I32Const(5)
	f.Op(I32Shl)
	f.LocalTee(e)
	f.LocalGet(write)
	f.I32Const(3)
	f.Op(I32Shl, I32Add)
	f.Mem(I64Load, 1, 3, wjTLB)
	f.LocalGet(p)
	f.I64Const(-4096)
	f.Op(I64And, I64Ne)
	f.If(Void)
	f.LocalGet(p)
	f.I32Const(1)
	f.LocalGet(kind)
	f.Call(fFill)
	f.Op(I32Eqz)
	f.If(Void)
	f.I32Const(0)
	f.Return()
	f.End()
	f.End()
	f.LocalGet(p)
	f.Op(I32WrapI64)
	f.LocalGet(e)
	f.Mem(I32Load, 1, 2, wjTLB+16)
	f.Op(I32Add)
	f.LocalSet(h)
	// k bytes in the first page: all of them, or the next page too.
	f.I32Const(4096)
	f.LocalGet(va)
	f.Op(I32WrapI64)
	f.I32Const(0xfff)
	f.Op(I32And, I32Sub)
	f.LocalTee(k)
	f.LocalGet(n)
	f.Op(I32GeU)
	f.If(Void)
	f.LocalGet(h)
	f.Return()
	f.End()
	f.LocalGet(p)
	f.LocalGet(va)
	f.Op(I64Eq)
	f.If(Void)
	f.LocalGet(va)
	f.I64Const(-4096)
	f.Op(I64And)
	f.I64Const(4096)
	f.Op(I64Add)
	f.LocalSet(p)
	f.Br(1)
	f.End()
	f.End()
	// The copy, in the registers: what it takes the place of is kept,
	// once in a run.
	get(wjRegs)
	f.LocalGet(off)
	f.Op(I32Add)
	f.LocalSet(at)
	get(wjCrossAt)
	f.Op(I32Eqz)
	f.If(Void)
	f.I32Const(wjCrossSave)
	f.LocalGet(at)
	f.I32Const(CrossMax)
	f.MemoryCopy(1, 0)
	put(wjCrossAt, func() { f.LocalGet(at) })
	f.End()
	f.LocalGet(at)
	f.LocalGet(h1)
	f.LocalGet(k)
	f.MemoryCopy(0, 0)
	f.LocalGet(at)
	f.LocalGet(k)
	f.Op(I32Add)
	f.LocalGet(h)
	f.LocalGet(n)
	f.LocalGet(k)
	f.Op(I32Sub)
	f.MemoryCopy(0, 0)
	put(wjCrossH1, func() { f.LocalGet(h1) })
	put(wjCrossH2, func() { f.LocalGet(h) })
	put(wjCrossK, func() { f.LocalGet(k) })
	put(wjCrossN, func() { f.LocalGet(n) })
	put(wjCrossOut, func() { f.LocalGet(write) })
	f.LocalGet(at)
	f.End()
	return f
}

func rtRun(tBlock uint32, fTLBClear, fJCClear, fXClear, fWalk, fPCheck, regPC uint32, guard int32, align uint64) *rfn {
	f := &rfn{params: 2}
	const cpu, regs = 0, 1
	pc, e, r, irq := f.local(I64), f.local(I32), f.local(I32), f.local(I32)
	b0, s0, used := f.local(I64), f.local(I64), f.local(I64)
	x, key, at := f.local(I32), f.local(I32), f.local(I32)
	host := f.local(I64)

	f.I32Const(0)
	f.LocalGet(regs)
	f.Mem(I32Store, 1, 2, wjRegs)

	// Another address space: nothing in the tables is good for it.
	f.LocalGet(cpu)
	f.Mem(I64Load, 0, 3, cpuPhysBase)
	f.I32Const(0)
	f.Mem(I64Load, 1, 3, wjPhys)
	f.Op(I64Ne)
	f.LocalGet(cpu)
	f.Mem(I64Load, 0, 3, cpuPGD)
	f.I32Const(0)
	f.Mem(I64Load, 1, 3, wjPGD)
	f.Op(I64Ne, I32Or)
	f.If(Void)
	f.Call(fTLBClear)
	f.Call(fJCClear)
	f.Call(fXClear)
	f.I32Const(0)
	f.I32Const(0)
	f.Mem(I32Load, 1, 2, wjSpaces)
	f.I32Const(1)
	f.Op(I32Add)
	f.Mem(I32Store, 1, 2, wjSpaces)
	for _, at := range [][2]uint32{{wjPhys, cpuPhysBase}, {wjPGD, cpuPGD}} {
		f.I32Const(0)
		f.LocalGet(cpu)
		f.Mem(I64Load, 0, 3, at[1])
		f.Mem(I64Store, 1, 3, at[0])
	}
	f.End()

	// The budget, at most 2^62 of it at once.
	f.LocalGet(cpu)
	f.Mem(I64Load, 0, 3, cpuBudget)
	f.LocalSet(b0)
	f.I32Const(0)
	f.LocalGet(b0)
	f.I64Const(1 << 62)
	f.LocalGet(b0)
	f.I64Const(1 << 62)
	f.Op(I64LtU)
	f.Select()
	f.LocalTee(s0)
	f.Mem(I64Store, 1, 3, wjBudget)
	f.LocalGet(cpu)
	f.Mem(I64Load, 0, 3, cpuIRQ)
	f.Op(I32WrapI64)
	f.LocalSet(irq)
	if guard >= 0 {
		f.LocalGet(regs)
		f.Mem(I32Load, 0, 2, uint32(guard))
		f.If(Void)
		f.I32Const(runShort)
		f.LocalSet(r)
		f.Else()
	}

	f.Block(Void)
	// A pending interrupt, which nothing can raise while the guest runs:
	// the host is single-threaded.
	f.LocalGet(irq)
	f.If(Void)
	f.LocalGet(irq)
	f.Mem(I32Load, 0, 2, 0)
	f.If(Void)
	f.I32Const(evInterrupt)
	f.LocalSet(r)
	f.Br(2)
	f.End()
	f.End()
	f.Loop(Void)
	f.I32Const(0)
	f.Mem(I64Load, 1, 3, wjBudget)
	f.I64Const(0)
	f.Op(I64LeS)
	f.If(Void)
	f.I32Const(evBudget)
	f.LocalSet(r)
	f.Br(2)
	f.End()
	f.LocalGet(regs)
	f.Mem(I64Load, 0, 3, regPC)
	f.LocalTee(pc)
	f.Op(I32WrapI64)
	f.I32Const(2)
	f.Op(I32ShrU)
	f.I32Const(wjJCN - 1)
	f.Op(I32And)
	f.I32Const(4)
	f.Op(I32Shl)
	f.LocalTee(e)
	f.Mem(I64Load, 1, 3, wjJC)
	f.LocalGet(pc)
	f.Op(I64Ne)
	// An empty place is all ones, which is no pc that code can run at.
	if align == 4 {
		f.LocalGet(pc)
		f.Op(I32WrapI64)
		f.I32Const(3)
		f.Op(I32And, I32Or)
	} else {
		f.LocalGet(pc)
		f.I64Const(48)
		f.Op(I64ShrU, I32WrapI64, I32Or)
	}
	f.If(Void)
	// Not in the jump cache: the block may still be known, at a page
	// that code ran from.
	f.Block(Void) // miss
	missHP := func(v func()) {
		f.I32Const(0)
		v()
		f.Mem(I32Store, 1, 2, wjMissHP)
	}
	if align == 4 {
		f.LocalGet(pc)
		f.Op(I32WrapI64)
		f.I32Const(3)
		f.Op(I32And)
		f.If(Void)
		missHP(func() { f.I32Const(-1) })
		f.Br(1)
		f.End()
	}
	f.LocalGet(pc)
	f.I64Const(12)
	f.Op(I64ShrU, I32WrapI64)
	f.I32Const(wjXN - 1)
	f.Op(I32And)
	f.I32Const(4)
	f.Op(I32Shl)
	f.LocalTee(x)
	f.Mem(I64Load, 1, 3, wjX)
	f.LocalGet(pc)
	f.I64Const(12)
	f.Op(I64ShrU, I64Ne)
	f.If(Void)
	// A page that code did not run from since a flush: good again if its
	// contents are those that the host found good, and otherwise the
	// host's to look at, at the page of the kernel's memory that the walk
	// finds.
	missHP(func() {
		f.LocalGet(pc)
		f.I64Const(int64(accessPerms[accExec]))
		f.Call(fWalk)
		f.LocalTee(host)
		f.I64Const(-1)
		f.Op(I64Eq)
		f.If(I32)
		f.I32Const(-1)
		f.Else()
		f.LocalGet(host)
		f.I64Const(12)
		f.Op(I64ShrU, I32WrapI64)
		f.End()
	})
	f.LocalGet(host)
	f.I64Const(-1)
	f.Op(I64Eq)
	f.BrIf(1)
	f.LocalGet(host)
	f.I64Const(12)
	f.Op(I64ShrU, I32WrapI64)
	f.Call(fPCheck)
	f.Op(I32Eqz)
	f.BrIf(1)
	// Good: among the pages that code runs from.
	xTable.fills(f, x)
	f.LocalGet(x)
	f.LocalGet(pc)
	f.I64Const(12)
	f.Op(I64ShrU)
	f.Mem(I64Store, 1, 3, wjX)
	f.LocalGet(x)
	f.LocalGet(host)
	f.I64Const(12)
	f.Op(I64ShrU, I32WrapI64)
	f.Mem(I32Store, 1, 2, wjX+8)
	f.End()
	missHP(func() {
		f.LocalGet(x)
		f.Mem(I32Load, 1, 2, wjX+8)
	})
	f.LocalGet(x)
	f.Mem(I32Load, 1, 2, wjX+8)
	f.I32Const(12)
	f.Op(I32Shl)
	f.LocalGet(pc)
	f.Op(I32WrapI64)
	f.I32Const(0xfff)
	f.Op(I32And, I32Or)
	f.LocalSet(key)
	bhSlot(f, key)
	f.LocalSet(at)
	f.Loop(Void)
	f.LocalGet(at)
	f.Mem(I32Load, 1, 2, wjBH)
	f.I32Const(-1)
	f.Op(I32Eq)
	f.BrIf(1)
	f.LocalGet(at)
	f.Mem(I32Load, 1, 2, wjBH)
	f.LocalGet(key)
	f.Op(I32Ne)
	f.If(Void)
	f.LocalGet(at)
	f.I32Const(8)
	f.Op(I32Add)
	f.I32Const(wjBHN*8 - 1)
	f.Op(I32And)
	f.LocalSet(at)
	f.Br(1)
	f.End()
	f.End()
	f.LocalGet(at)
	f.Mem(I32Load, 1, 2, wjBH+4)
	f.I32Const(0)
	f.Op(I32LtS)
	f.BrIf(0)
	// Found: into the jump cache with it.
	jcTable.fills(f, e)
	f.LocalGet(e)
	f.LocalGet(pc)
	f.Mem(I64Store, 1, 3, wjJC)
	f.LocalGet(e)
	f.LocalGet(at)
	f.Mem(I32Load, 1, 2, wjBH+4)
	f.Mem(I32Store, 1, 2, wjJC+8)
	f.Br(1) // to the call
	f.End() // miss
	f.I32Const(runMiss)
	f.LocalSet(r)
	f.Br(2)
	f.End()
	f.LocalGet(regs)
	f.LocalGet(pc)
	f.I64Const(-4096)
	f.Op(I64And)
	f.LocalGet(e)
	f.Mem(I32Load, 1, 2, wjJC+8)
	f.CallIndirect(tBlock)
	f.LocalTee(r)
	f.Op(I32Eqz)
	f.BrIf(0)
	// No budget left is the budget's event, as before any block.
	f.LocalGet(r)
	f.I32Const(wbShort)
	f.Op(I32Eq)
	f.I32Const(0)
	f.Mem(I64Load, 1, 3, wjBudget)
	f.Op(I64Eqz, I32And)
	f.If(Void)
	f.I32Const(evBudget)
	f.LocalSet(r)
	f.Br(2)
	f.End()
	// A page fault that fill found is the event; otherwise wbSyscall is
	// the event, wbHost runStep, wbShort runShort and wbPage runPage.
	f.LocalGet(r)
	f.I32Const(wbHost)
	f.Op(I32Eq)
	f.I32Const(0)
	f.Mem(I32Load, 1, 2, wjFault)
	f.Op(I32And)
	f.If(Void)
	f.I32Const(0)
	f.I32Const(0)
	f.Mem(I32Store, 1, 2, wjFault)
	f.I32Const(evFault)
	f.LocalSet(r)
	f.Br(2)
	f.End()
	f.I32Const(evSyscall)
	f.I32Const(-1)
	f.LocalGet(r)
	f.Op(I32Sub)
	f.LocalGet(r)
	f.I32Const(wbSyscall)
	f.Op(I32Eq)
	f.Select()
	f.LocalSet(r)
	f.End()
	f.End()
	if guard >= 0 {
		f.End()
	}

	// The registers as they were where an access that crossed into the
	// next page had its copy.
	f.I32Const(0)
	f.Mem(I32Load, 1, 2, wjCrossAt)
	f.LocalTee(at)
	f.If(Void)
	f.LocalGet(at)
	f.I32Const(wjCrossSave)
	f.I32Const(CrossMax)
	f.MemoryCopy(0, 1)
	f.I32Const(0)
	f.I32Const(0)
	f.Mem(I32Store, 1, 2, wjCrossAt)
	f.I32Const(0)
	f.I32Const(0)
	f.Mem(I32Store, 1, 2, wjCrossOut)
	f.End()

	// What the budget lost, the count gained.
	f.LocalGet(s0)
	f.I32Const(0)
	f.Mem(I64Load, 1, 3, wjBudget)
	f.Op(I64Sub)
	f.LocalSet(used)
	f.LocalGet(cpu)
	f.LocalGet(b0)
	f.LocalGet(used)
	f.Op(I64Sub)
	f.Mem(I64Store, 0, 3, cpuBudget)
	f.LocalGet(cpu)
	f.LocalGet(cpu)
	f.Mem(I64Load, 0, 3, cpuICount)
	f.LocalGet(used)
	f.Op(I64Add)
	f.Mem(I64Store, 0, 3, cpuICount)
	f.LocalGet(r)
	f.I32Const(0)
	f.Op(I32GeS)
	f.If(Void)
	for at := uint32(cpuEvent); at < cpuEvent+cpuEvBytes; at += 8 {
		f.LocalGet(cpu)
		f.I64Const(0)
		f.Mem(I64Store, 0, 3, at)
	}
	f.LocalGet(cpu)
	f.LocalGet(r)
	f.Mem(I32Store, 0, 2, cpuEvent)
	f.LocalGet(r)
	f.I32Const(evFault)
	f.Op(I32Eq)
	f.If(Void)
	f.LocalGet(cpu)
	f.I32Const(0)
	f.Mem(I32Load, 1, 2, wjFaultAcc)
	f.Mem(I32Store, 0, 2, cpuEvAcc)
	f.LocalGet(cpu)
	f.I32Const(0)
	f.Mem(I64Load, 1, 3, wjFaultVA)
	f.Mem(I64Store, 0, 3, cpuEvAddr)
	f.End()
	f.End()
	f.LocalGet(r)
	f.End()
	return f
}

func rtJCPut() *rfn {
	f := &rfn{params: 3}
	e := f.local(I32)
	f.LocalGet(0)
	f.I32Const(2)
	f.Op(I32ShrU)
	f.I32Const(wjJCN - 1)
	f.Op(I32And)
	f.I32Const(4)
	f.Op(I32Shl)
	f.LocalSet(e)
	jcTable.fills(f, e)
	f.LocalGet(e)
	f.LocalGet(0)
	f.Op(I64ExtendI32U)
	f.LocalGet(1)
	f.Op(I64ExtendI32U)
	f.I64Const(32)
	f.Op(I64Shl, I64Or)
	f.Mem(I64Store, 1, 3, wjJC)
	f.LocalGet(e)
	f.LocalGet(2)
	f.Mem(I32Store, 1, 2, wjJC+8)
	f.End()
	return f
}

func rtFlush(fTLBClear, fJCClear, fXClear uint32) *rfn {
	f := &rfn{params: 4}
	start, end, vpn, last := f.local(I64), f.local(I64), f.local(I64), f.local(I64)
	e, j, stop := f.local(I32), f.local(I32), f.local(I32)
	for k, l := range []uint32{start, end} {
		f.LocalGet(uint32(2 * k))
		f.Op(I64ExtendI32U)
		f.LocalGet(uint32(2*k + 1))
		f.Op(I64ExtendI32U)
		f.I64Const(32)
		f.Op(I64Shl, I64Or)
		f.LocalSet(l)
	}
	f.LocalGet(start)
	f.I64Const(12)
	f.Op(I64ShrU)
	f.LocalSet(vpn)
	f.LocalGet(end)
	f.I64Const(1)
	f.Op(I64Sub)
	f.I64Const(12)
	f.Op(I64ShrU)
	f.LocalSet(last)
	// All of it: when asked for, or for more than 16 pages.
	f.LocalGet(end)
	f.Op(I64Eqz)
	f.LocalGet(end)
	f.LocalGet(start)
	f.Op(I64LeU, I32Or)
	f.LocalGet(last)
	f.LocalGet(vpn)
	f.Op(I64Sub)
	f.I64Const(16)
	f.Op(I64GeU, I32Or)
	f.If(Void)
	f.Call(fTLBClear)
	f.Call(fJCClear)
	f.Call(fXClear)
	f.Return()
	f.End()
	f.Loop(Void)
	// The page's place among those that code ran from.
	f.LocalGet(vpn)
	f.Op(I32WrapI64)
	f.I32Const(wjXN - 1)
	f.Op(I32And)
	f.I32Const(4)
	f.Op(I32Shl)
	f.LocalTee(e)
	f.Mem(I64Load, 1, 3, wjX)
	f.LocalGet(vpn)
	f.Op(I64Eq)
	f.If(Void)
	f.LocalGet(e)
	f.I64Const(-1)
	f.Mem(I64Store, 1, 3, wjX)
	f.End()
	// The page's entry.
	f.LocalGet(vpn)
	f.Op(I32WrapI64)
	f.I32Const(wjTLBN - 1)
	f.Op(I32And)
	f.I32Const(5)
	f.Op(I32Shl)
	f.LocalTee(e)
	f.Mem(I64Load, 1, 3, wjTLB)
	f.I64Const(12)
	f.Op(I64ShrU)
	f.LocalGet(vpn)
	f.Op(I64Eq)
	f.LocalGet(e)
	f.Mem(I64Load, 1, 3, wjTLB+8)
	f.I64Const(12)
	f.Op(I64ShrU)
	f.LocalGet(vpn)
	f.Op(I64Eq, I32Or)
	f.If(Void)
	f.LocalGet(e)
	f.I64Const(-1)
	f.Mem(I64Store, 1, 3, wjTLB)
	f.LocalGet(e)
	f.I64Const(-1)
	f.Mem(I64Store, 1, 3, wjTLB+8)
	f.End()
	// The page's places in the jump cache: 1024 in a row.
	f.LocalGet(vpn)
	f.Op(I32WrapI64)
	f.I32Const(10)
	f.Op(I32Shl)
	f.I32Const(wjJCN - 1)
	f.Op(I32And)
	f.I32Const(4)
	f.Op(I32Shl)
	f.LocalTee(j)
	f.I32Const(1024 * 16)
	f.Op(I32Add)
	f.LocalSet(stop)
	f.Loop(Void)
	f.LocalGet(j)
	f.Mem(I64Load, 1, 3, wjJC)
	f.I64Const(12)
	f.Op(I64ShrU)
	f.LocalGet(vpn)
	f.Op(I64Eq)
	f.If(Void)
	f.LocalGet(j)
	f.I64Const(-1)
	f.Mem(I64Store, 1, 3, wjJC)
	f.End()
	f.LocalGet(j)
	f.I32Const(16)
	f.Op(I32Add)
	f.LocalTee(j)
	f.LocalGet(stop)
	f.Op(I32LtU)
	f.BrIf(0)
	f.End()
	f.LocalGet(vpn)
	f.I64Const(1)
	f.Op(I64Add)
	f.LocalTee(vpn)
	f.LocalGet(last)
	f.Op(I64LeU)
	f.BrIf(0)
	f.End()
	f.End()
	return f
}

func rtProtect(on bool, fTLBClear uint32) *rfn {
	f := &rfn{params: 1}
	f.LocalGet(0)
	f.I32Const(3)
	f.Op(I32ShrU)
	f.LocalGet(0)
	f.I32Const(3)
	f.Op(I32ShrU)
	f.Mem(I32Load8U, 1, 0, wjCode)
	f.I32Const(1)
	f.LocalGet(0)
	f.I32Const(7)
	f.Op(I32And, I32Shl)
	if on {
		f.Op(I32Or)
	} else {
		f.I32Const(-1)
		f.Op(I32Xor, I32And)
	}
	f.Mem(I32Store8, 1, 0, wjCode)
	if on {
		f.Call(fTLBClear)
	}
	f.End()
	return f
}

// Chain emits the end of a block's function: a tail call of the module's
// chain (function 1), which tail-calls the block at the pc in the local pc
// if the local code is ResultContinue and the jump cache has one, and
// otherwise returns code. regs is the function's first parameter. e and
// align are not used: chain has its own, from Module.
func Chain(c *Code, regs, pc, code, e uint32, align uint64) {
	if !Chaining {
		c.LocalGet(code)
		return
	}
	c.LocalGet(regs)
	c.LocalGet(pc)
	c.LocalGet(code)
	c.ReturnCall(chainFunc)
}

// chainFunc is the index of chain in the modules of blocks.
const chainFunc = 1

// chain is the code of the function chain(regs, pc, code): the tail of
// every block of a module, there once.
func chain(align uint64) *Code {
	const regs, pc, code, e = 0, 1, 2, 3
	c := new(Code)
	c.LocalGet(code)
	c.Op(I32Eqz)
	c.If(Void)
	c.LocalGet(pc)
	c.Op(I32WrapI64)
	c.I32Const(2)
	c.Op(I32ShrU)
	c.I32Const(wjJCN - 1)
	c.Op(I32And)
	c.I32Const(4)
	c.Op(I32Shl)
	c.LocalTee(e)
	c.Mem(I64Load, 1, 3, wjJC)
	c.LocalGet(pc)
	c.Op(I64Eq)
	if align == 4 {
		c.LocalGet(pc)
		c.Op(I32WrapI64)
		c.I32Const(3)
		c.Op(I32And, I32Eqz, I32And)
	} else {
		c.LocalGet(pc)
		c.I64Const(48)
		c.Op(I64ShrU, I64Eqz, I32And)
	}
	c.If(Void)
	c.LocalGet(regs)
	c.LocalGet(pc)
	c.I64Const(-4096)
	c.Op(I64And)
	c.LocalGet(e)
	c.Mem(I32Load, 1, 2, wjJC+8)
	c.ReturnCallIndirect(blockType)
	c.End()
	c.End()
	c.LocalGet(code)
	c.End()
	return c
}

// Chaining has blocks call the next one themselves (Chain): a switch, for
// measuring.
var Chaining = true

// blockType is the index of the type of blocks' functions in their
// modules (Module).
const blockType = 0

// How an access that Lookup emits uses memory: a load, a store, or both,
// of which a fault is the interpreter's to report (it reads first); Peek
// is a load whose fault is the interpreter's to report, as one of SVE or a
// masked one of AVX-512, that may not touch all that it looks up.
const (
	Load = iota
	Store
	Modify
	Peek
)

// Cross, in the access that fill is given, says that the access may cross
// into the next page (LookupCross); uncross is the end of one that writes
// (Uncross). CrossMax is the most bytes of one.
const (
	Cross    = 4
	uncross  = 8
	CrossMax = 64
)

// LookupCross is Lookup for an access of at most CrossMax bytes that may
// cross into the next page, which the table always misses: where it does,
// fill looks up both pages for access as Lookup does each, and copies the
// bytes of both to the CrossMax bytes at offset scratch of the registers
// that run was given, whose contents run puts back before it returns; the
// address that LookupCross leaves is the copy's then, which translated code
// accesses as it would the bytes. Faults are as Lookup has them, of the
// first page that faults. After a miss, the address goes through got (an
// i32 local), which is not zero then: an access that writes has Uncross
// after it, for the copy to go to both pages, which leaves a store that
// faults in its second page nothing stored in its first. Of the guest's
// registers, the bytes at scratch have to be ones that translated code does
// not use.
func LookupCross(c *Code, va, e, got uint32, size, access int, scratch, fill uint32, fail func()) {
	lookupTag(c, va, e, size, access)
	c.If(I32)
	c.LocalGet(va)
	c.I32Const(int32(scratch))
	c.I32Const(int32(access | Cross | size<<4))
	c.Call(fill)
	c.LocalTee(got)
	c.Op(I32Eqz)
	c.If(Void)
	fail()
	c.End()
	c.LocalGet(got)
	c.Else()
	lookupHit(c, va, e)
	c.End()
}

// Uncross emits the end of an access that LookupCross looked up for a
// write, with its local got: the copy goes to both pages, if the access
// crossed into the next, and got is zero again.
func Uncross(c *Code, fill, got uint32) {
	c.LocalGet(got)
	c.If(Void)
	c.I64Const(0)
	c.I32Const(0)
	c.I32Const(uncross)
	c.Call(fill)
	c.LocalSet(got)
	c.End()
}

// Lookup emits the look-up of a guest access of size bytes at the address
// in local va (i64): it leaves the address in the kernel's memory on the
// stack (i32), after it put the page in the table with fill if it was not
// there. If fill cannot, fail emits what leaves the block for the host
// (ResultHost), which the runtime turns into a page fault where fill found
// one. e is an i32 local that it uses.
func Lookup(c *Code, va, e uint32, size int, access int, fill uint32, fail func()) {
	LookupSplit(c, va, e, size, access, fill, fail, nil)
}

// LookupSplit is Lookup for an access that may cross into the next page,
// which the table always misses: on such a miss, split, if not nil, emits
// the access of two pages in place of fill, and has to branch out past
// what makes the access with the address that Lookup leaves. An access in
// one page runs the same code as Lookup's.
func LookupSplit(c *Code, va, e uint32, size int, access int, fill uint32, fail, split func()) {
	lookupTag(c, va, e, size, access)
	c.If(Void)
	if split != nil {
		c.LocalGet(va)
		c.Op(I32WrapI64)
		c.I32Const(0xfff)
		c.Op(I32And)
		c.I32Const(int32(4096 - size))
		c.Op(I32GtU)
		c.If(Void)
		split()
		c.Else()
	}
	c.LocalGet(va)
	c.I32Const(int32(size))
	c.I32Const(int32(access))
	c.Call(fill)
	c.Op(I32Eqz)
	c.If(Void)
	fail()
	c.End()
	if split != nil {
		c.End()
	}
	c.End()
	lookupHit(c, va, e)
}

// lookupTag pushes whether the table misses the access of size bytes at
// va, with the place of its entry in local e.
func lookupTag(c *Code, va, e uint32, size int, access int) {
	c.LocalGet(va)
	c.I64Const(12)
	c.Op(I64ShrU, I32WrapI64)
	c.I32Const(wjTLBN - 1)
	c.Op(I32And)
	c.I32Const(5)
	c.Op(I32Shl)
	c.LocalTee(e)
	tag := uint32(wjTLB)
	if access == Store || access == Modify {
		tag += 8
	}
	c.Mem(I64Load, 1, 3, tag)
	c.LocalGet(va)
	if size > 1 {
		c.I64Const(int64(size - 1))
		c.Op(I64Add)
	}
	c.I64Const(-4096)
	c.Op(I64And, I64Ne)
}

// lookupHit pushes the kernel's address of va, from its entry at e.
func lookupHit(c *Code, va, e uint32) {
	c.LocalGet(va)
	c.Op(I32WrapI64)
	c.LocalGet(e)
	c.Mem(I32Load, 1, 2, wjTLB+16)
	c.Op(I32Add)
}

// The reflected polynomials of the CRCs that guests compute: CRC-32
// (IEEE) and CRC-32C (Castagnoli).
const (
	CRC32IEEE       = 0xedb88320
	CRC32Castagnoli = 0x82f63b78
)

// CRC32 emits the steps of a reflected CRC of polynomial poly for bits
// bits of data, which are XORed into the CRC on the stack, an i64: it
// leaves the CRC in local crc, and uses local k, both of i64.
func CRC32(c *Code, crc, k uint32, bits int, poly int64) {
	c.LocalSet(crc)
	c.I64Const(int64(bits))
	c.LocalSet(k)
	c.Loop(Void)
	// A step for each bit: the polynomial where the low bit is set.
	c.LocalGet(crc)
	c.I64Const(1)
	c.Op(I64ShrU)
	c.I64Const(poly)
	c.I64Const(0)
	c.LocalGet(crc)
	c.I64Const(1)
	c.Op(I64And, I64Sub, I64And, I64Xor)
	c.LocalSet(crc)
	c.LocalGet(k)
	c.I64Const(1)
	c.Op(I64Sub)
	c.LocalTee(k)
	c.Op(I64Eqz, I32Eqz)
	c.BrIf(0)
	c.End()
}

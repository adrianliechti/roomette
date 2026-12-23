package x64

import (
	"math/bits"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
	"github.com/adrianliechti/roomette/internal/mmu"
	x "golang.org/x/arch/x86/x86asm"
)

func (c *CPU) step() bool {
	i := c.inst
	op := i.Op
	a, b := i.Args[0], i.Args[1]
	n := c.width(a)
	switch op {
	case x.LFENCE, x.MFENCE, x.SFENCE:
		// Among several CPUs a load after MFENCE waits for the stores
		// before it, which no other access of the host's does.
		if c.order.fences {
			host.Fence()
		}
	case x.NOP, x.PAUSE, x.PREFETCHT0, x.PREFETCHT1, x.PREFETCHT2, x.PREFETCHNTA, x.PREFETCHW:
	case x.CLFLUSH:
		// Code fetch revalidates its bytes, including writes through aliases.
		c.page(c.address(a.(x.Mem), true), 0)
	case x.MOV, x.MOVNTI:
		for _, arg := range i.Args[:2] {
			if r, ok := arg.(x.Reg); ok && r >= x.CR0 && r <= x.TR7 {
				c.event, c.addr = gpf, c.r.rip
				return true
			}
		}
		v := c.read(b, n)
		return c.write(a, n, v)
	case x.MOVZX, x.MOVSX, x.MOVSXD:
		w := c.width(b)
		v := c.read(b, w)
		if op != x.MOVZX {
			v = uint64(signed(v, w))
		}
		c.write(a, n, v)
	case x.LEA:
		m, ok := b.(x.Mem)
		if !ok {
			return false
		}
		c.write(a, n, c.address(m, false))
	case x.CBW:
		c.write(x.AX, 2, uint64(int8(c.reg(x.AL))))
	case x.CWDE:
		c.write(x.EAX, 4, uint64(int16(c.reg(x.AX))))
	case x.CDQE:
		c.write(x.RAX, 8, uint64(int32(c.reg(x.EAX))))
	case x.CWD:
		c.write(x.DX, 2, uint64(int16(c.reg(x.AX))>>15))
	case x.CDQ:
		c.write(x.EDX, 4, uint64(int32(c.reg(x.EAX))>>31))
	case x.CQO:
		c.write(x.RDX, 8, uint64(int64(c.reg(x.RAX))>>63))
	case x.ADD, x.ADC, x.SUB, x.SBB, x.CMP, x.INC, x.DEC, x.NEG, x.NOT, x.AND, x.OR, x.XOR, x.TEST, x.XADD:
		c.alu(op, a, b, n)
	case x.XCHG:
		v, w := c.read(a, n), c.read(b, n)
		if m, ok := b.(x.Mem); ok {
			if c.write(m, n, v) {
				c.write(a, n, w)
			}
		} else if c.write(a, n, w) {
			c.write(b, n, v)
		}
	case x.CMPXCHG:
		v, s := c.read(a, n), c.read(b, n)
		if c.event != running {
			return true
		}
		t := c.reg(Acc(n))
		_, f := addFlags(t, v, 0, n, true)
		// A failed memory comparison is also a write cycle.
		if t == v {
			c.write(a, n, s)
		} else {
			if _, ok := a.(x.Mem); ok && !c.write(a, n, v) {
				return true
			}
			c.write(Acc(n), n, v)
		}
		if c.event == running {
			c.r.flags = c.r.flags&^ArithmeticFlags | f
		}
	case x.CMPXCHG8B:
		m := a.(x.Mem)
		v := c.read(m, 8)
		match := v == c.reg(x.EDX)<<32|c.reg(x.EAX)
		newValue := v
		if match {
			newValue = c.reg(x.ECX)<<32 | c.reg(x.EBX)
		}
		if c.write(m, 8, newValue) {
			c.r.flags = c.r.flags&^ZF | flag(match, ZF)
			if !match {
				c.write(x.EAX, 4, v)
				c.write(x.EDX, 4, v>>32)
			}
		}
	case x.IMUL, x.MUL:
		c.product(op, n)
	case x.IDIV, x.DIV:
		c.divide(op, n)
	case x.SHL, x.SHR, x.SAR, x.ROL, x.ROR, x.RCL, x.RCR:
		c.shift(op, a, nil, b, n)
	case x.SHLD, x.SHRD:
		c.shift(op, a, b, i.Args[2], n)
	case x.BSWAP:
		v := bits.ReverseBytes64(c.read(a, n))
		c.write(a, n, v>>(64-8*n))
	case x.BSF, x.BSR, x.TZCNT, x.LZCNT:
		// REP BSF/BSR decode as TZCNT/LZCNT but use the baseline
		// operation when BMI1/ABM are absent from CPUID.
		v := c.read(b, n) & Mask(n)
		if c.event != running {
			return true
		}
		if op == x.TZCNT && c.isa&IsaBMI1 != 0 || op == x.LZCNT && c.isa&IsaLZCNT != 0 {
			count := min(n*8, bits.TrailingZeros64(v))
			if op == x.LZCNT {
				count = n*8 - bits.Len64(v)
			}
			c.r.flags = c.r.flags&^ArithmeticFlags | flag(v == 0, CF) | flag(count == 0, ZF)
			return c.write(a, n, uint64(count))
		}
		c.r.flags = c.r.flags&^ZF | flag(v == 0, ZF)
		if v != 0 {
			index := bits.TrailingZeros64(v)
			if op == x.BSR || op == x.LZCNT {
				index = bits.Len64(v) - 1
			}
			c.write(a, n, uint64(index))
		}
	case x.BT, x.BTR, x.BTS, x.BTC:
		bit := c.read(b, n)
		if m, ok := a.(x.Mem); ok {
			if _, ok := b.(x.Reg); ok {
				m.Disp += int64(n) * (signed(bit, n) >> bits.TrailingZeros(uint(n*8)))
			}
			a = m
		}
		bit &= uint64(n*8 - 1)
		v := c.read(a, n)
		f := (v >> bit) & 1
		switch op {
		case x.BTR:
			c.write(a, n, v&^(1<<bit))
		case x.BTS:
			c.write(a, n, v|1<<bit)
		case x.BTC:
			c.write(a, n, v^1<<bit)
		}
		if c.event == running {
			c.r.flags = c.r.flags&^CF | f
		}
	case x.JMP:
		c.next = c.read(a, 8)
	case x.CALL:
		target := c.read(a, 8)
		c.push(c.next, 8)
		c.next = target
	case x.RET:
		sp := c.r.gpr[4]
		c.next = c.stack(sp, 8)
		if c.event == running {
			c.r.gpr[4] = sp + 8 + c.read(a, 2)
		}
	case x.PUSH, x.PUSHF, x.PUSHFQ:
		w := StackWidth(i)
		v := c.r.flags &^ uint64(1<<16|1<<17)
		if op == x.PUSH {
			v = c.read(a, w)
		}
		c.push(v, w)
	case x.POP, x.POPF, x.POPFQ:
		w := StackWidth(i)
		sp := c.r.gpr[4]
		v := c.stack(sp, w)
		if c.event != running {
			return true
		}
		c.r.gpr[4] += uint64(w)
		if op == x.POP {
			if !c.write(a, w, v) {
				c.r.gpr[4] = sp
				return false
			}
		} else {
			user := (ArithmeticFlags | DF | 1<<8 | 1<<18 | 1<<21) & Mask(w)
			c.r.flags = c.r.flags&^user | v&user | 2
		}
	case x.LEAVE:
		bp := c.r.gpr[5]
		w := StackWidth(i)
		v := c.stack(bp, w)
		if c.event == running {
			c.r.gpr[4] = bp + uint64(w)
			c.r.gpr[5] = bp&^Mask(w) | v
		}
	case x.JCXZ, x.JECXZ, x.JRCXZ, x.LOOP, x.LOOPE, x.LOOPNE:
		r := x.RCX
		if i.AddrSize == 32 {
			r = x.ECX
		}
		v := c.reg(r)
		take := v == 0
		if op == x.LOOP || op == x.LOOPE || op == x.LOOPNE {
			c.write(r, c.width(r), v-1)
			take = c.reg(r) != 0 && (op == x.LOOP || (op == x.LOOPE) == (c.r.flags&ZF != 0))
		}
		if take {
			c.next = c.read(a, 8)
		}
	case x.CLC:
		c.r.flags &^= CF
	case x.CMC:
		c.r.flags ^= CF
	case x.STC:
		c.r.flags |= CF
	case x.CLD:
		c.r.flags &^= DF
	case x.STD:
		c.r.flags |= DF
	case x.LAHF, x.SAHF:
		if c.isa&IsaLAHF == 0 {
			return false
		}
		if op == x.LAHF {
			c.write(x.AH, 1, c.r.flags&0xd5|2)
		} else {
			c.r.flags = c.r.flags&^0xd5 | c.reg(x.AH)&0xd5
		}
	case x.CPUID:
		c.cpuid()
	case x.RDTSC, x.RDTSCP:
		tsc := c.clock()
		c.write(x.EAX, 4, tsc)
		c.write(x.EDX, 4, tsc>>32)
		if op == x.RDTSCP {
			c.write(x.ECX, 4, 0)
		}
	case x.SYSCALL:
		c.r.gpr[1], c.r.gpr[11] = c.next, c.r.flags
		c.event, c.detail = syscall, 0
	case x.INT:
		imm := c.read(a, 1)
		switch imm {
		case 3:
			c.event, c.detail, c.addr = breakpoint, uint64(i.Opcode>>24), c.r.rip
		case 0x80:
			c.event, c.detail = syscall, 1
		default:
			c.event, c.detail, c.addr = gpf, (imm<<3)|2, c.r.rip
		}
	case x.HLT, x.CLI, x.STI, x.RDMSR, x.WRMSR, x.IN, x.OUT:
		c.event, c.detail, c.addr = gpf, 0, c.r.rip
	case x.STOSB, x.STOSW, x.STOSD, x.STOSQ, x.MOVSB, x.MOVSW, x.MOVSD, x.MOVSQ, x.LODSB, x.LODSW, x.LODSD, x.LODSQ, x.SCASB, x.SCASW, x.SCASD, x.SCASQ, x.CMPSB, x.CMPSW, x.CMPSD, x.CMPSQ:
		c.stringOp()
	default:
		switch {
		case op >= x.CMOVA && op <= x.CMOVS:
			v := c.read(b, n)
			if c.condition(op) {
				c.write(a, n, v)
			} else if n == 4 && c.event == running {
				c.write(a, n, c.read(a, n))
			}
		case op >= x.SETA && op <= x.SETS:
			c.write(a, 1, flag(c.condition(op), 1))
		case op >= x.JA && op <= x.JS:
			if c.condition(op) {
				c.next = c.read(a, 8)
			}
		default:
			return c.vector()
		}
	}
	return true
}

func StackWidth(i *x.Inst) int {
	if i.DataSize == 16 {
		return 2
	}
	return 8
}

func (c *CPU) cpuid() {
	r := &c.r.gpr
	a, b, e, d := c.cpuidLeaf(uint32(r[0]), uint32(r[1]))
	r[0], r[3], r[1], r[2] = uint64(a), uint64(b), uint64(e), uint64(d)
}

// CPUID is EAX, EBX, ECX and EDX of a leaf of the guest's CPU with the
// features isa, for a CPU of the host that takes its place.
func CPUID(isa uint64, leaf, sub uint32) (a, b, c, d uint32) {
	cpu := CPU{isa: isa, r: new(registers)}
	cpu.r.xcr0 = cpu.xsaveFeatures()
	return cpu.cpuidLeaf(leaf, sub)
}

func (c *CPU) cpuidLeaf(leaf, sub uint32) (a, b, e, d uint32) {
	switch leaf {
	case 0:
		a, b, d, e = 7, 0x756e6547, 0x49656e69, 0x6c65746e // GenuineIntel
		if c.isa&isaXSAVE != 0 {
			a = 0xd
		}
	case 1:
		a, b = 0x00000663, 1<<16|8<<8
		e = c.featureECX()
		d = 1<<0 | 1<<4 | 1<<8 | 1<<15 | 1<<19 | 1<<23 | 1<<24 | 1<<25 | 1<<26
	case 7:
		if sub == 0 {
			b = c.featureEBX7()
		}
	case 0xd:
		a, b, e, d = c.xsaveLeaf(sub)
	case 0x80000000:
		a = 0x80000001
	case 0x80000001:
		d = 1<<11 | 1<<20 | 1<<27 | 1<<29
		e = uint32(flag(c.isa&IsaLAHF != 0, 1) | flag(c.isa&IsaLZCNT != 0, 1<<5))
	}
	return
}

func (c *CPU) stringOp() {
	i := c.inst
	n := 1
	switch i.Op {
	case x.MOVSW, x.LODSW, x.CMPSW, x.SCASW, x.STOSW:
		n = 2
	case x.MOVSD, x.LODSD, x.CMPSD, x.SCASD, x.STOSD:
		n = 4
	case x.MOVSQ, x.LODSQ, x.CMPSQ, x.SCASQ, x.STOSQ:
		n = 8
	}
	src, dst, count := x.RSI, x.RDI, x.RCX
	if i.AddrSize == 32 {
		src, dst, count = x.ESI, x.EDI, x.ECX
	}
	rep := byte(0)
	for _, p := range i.Prefix {
		if p&x.PrefixIgnored == 0 && (byte(p) == 0xf2 || byte(p) == 0xf3) {
			rep = byte(p)
		}
	}
	if rep != 0 && c.reg(count) == 0 {
		return
	}
	if rep != 0 && i.AddrSize == 64 && c.r.flags&DF == 0 && c.repeat(n) {
		return
	}
	var changeSrc, changeDst, compare bool
	switch i.Op {
	case x.MOVSB, x.MOVSW, x.MOVSD, x.MOVSQ:
		v := c.read(i.Args[1], n)
		c.write(i.Args[0], n, v)
		changeSrc, changeDst = true, true
	case x.LODSB, x.LODSW, x.LODSD, x.LODSQ:
		c.write(Acc(n), n, c.read(i.Args[1], n))
		changeSrc = true
	case x.STOSB, x.STOSW, x.STOSD, x.STOSQ:
		c.write(i.Args[0], n, c.reg(Acc(n)))
		changeDst = true
	default:
		a, b := c.read(i.Args[0], n), c.read(i.Args[1], n)
		if c.event != running {
			return
		}
		_, f := addFlags(a, b, 0, n, true)
		c.r.flags = c.r.flags&^ArithmeticFlags | f
		compare, changeDst = true, true
		changeSrc = i.Op == x.CMPSB || i.Op == x.CMPSW || i.Op == x.CMPSD || i.Op == x.CMPSQ
	}
	if c.event != running {
		return
	}
	step := uint64(n)
	if c.r.flags&DF != 0 {
		step = -step
	}
	if changeSrc {
		c.write(src, c.width(src), c.reg(src)+step)
	}
	if changeDst {
		c.write(dst, c.width(dst), c.reg(dst)+step)
	}
	if rep != 0 {
		c.write(count, c.width(count), c.reg(count)-1)
		if c.reg(count) != 0 && (!compare || (rep == 0xf3) == (c.r.flags&ZF != 0)) {
			c.next = c.r.rip
		}
	}
}

// repeat runs as much of a repeated MOVS or STOS as stays in the pages that
// it starts in, in one go: that is what copies and fills memory in programs
// that leave it to the processor. It reports whether it did; an element
// that spans two pages, and the other string instructions, go one at a
// time. A fault is taken before anything of its element changes, with the
// registers at that element.
func (c *CPU) repeat(n int) bool {
	i := c.inst
	size := uint64(n)
	dst, count := c.r.gpr[7], c.r.gpr[1]
	room := (4096 - dst&4095) / size
	var from []byte
	switch i.Op {
	case x.MOVSB, x.MOVSW, x.MOVSD, x.MOVSQ:
		if m, ok := i.Args[1].(x.Mem); !ok || m.Segment == x.FS || m.Segment == x.GS {
			return false
		}
		src := c.r.gpr[6]
		room = min(room, (4096-src&4095)/size)
		if room == 0 {
			return false
		}
		p := c.page(src, 0)
		if p == nil {
			return true
		}
		from = p[src&4095:]
	case x.STOSB, x.STOSW, x.STOSD, x.STOSQ:
		if room == 0 {
			return false
		}
	default:
		return false
	}
	k := min(count, room)
	p := c.page(dst, 1)
	if p == nil {
		return true
	}
	to := p[dst&4095:][:k*size]
	if from == nil {
		if c.shared {
			sharedSTOS(to, c.r.gpr[0], n)
		} else {
			var v [8]byte
			le.PutUint64(v[:], c.r.gpr[0])
			for done := mmu.Copy(to, v[:n]); done < len(to); done *= 2 {
				mmu.Copy(to[done:], to[:done])
			}
		}
	} else {
		from = from[:len(to)]
		if d, s := uintptr(unsafe.Pointer(&to[0])), uintptr(unsafe.Pointer(&from[0])); d > s && d-s < uintptr(len(to)) {
			// The elements written are read again further on.
			for at := 0; at < len(to); at += n {
				mmu.Copy(to[at:at+n], from[at:at+n])
			}
		} else {
			mmu.Copy(to, from)
		}
		c.r.gpr[6] += k * size
	}
	c.r.gpr[7] += k * size
	c.r.gpr[1] -= k
	if c.r.gpr[1] != 0 {
		c.next = c.r.rip
	}
	return true
}

// sharedSTOS builds its pattern from the accumulator in private memory.
// Another CPU may change any element as soon as this CPU has stored it.
func sharedSTOS(to []byte, value uint64, n int) {
	type block [64]byte
	var pattern block
	le.PutUint64(pattern[:], value)
	for filled := n; filled < min(len(to), len(pattern)); filled *= 2 {
		copy(pattern[filled:2*filled], pattern[:filled])
	}
	// Keep unaligned elements whole. Once aligned, each full block has
	// its own destination, and Copy writes each byte of the tail once.
	for len(to) > 0 && uintptr(unsafe.Pointer(&to[0]))%uintptr(len(pattern)) != 0 {
		mmu.Copy(to[:n], pattern[:n])
		to = to[n:]
	}
	blocks := unsafe.Slice((*block)(unsafe.Pointer(unsafe.SliceData(to))), len(to)/len(pattern))
	for i := range blocks {
		blocks[i] = pattern
	}
	mmu.Copy(to[len(blocks)*len(pattern):], pattern[:])
}

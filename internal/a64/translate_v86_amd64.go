package a64

// The instructions of ARMv8.1 to ARMv8.6 that the interpreter (cpu.go and
// the exec files, with pauth.go) runs, on an x86-64 host: the ones that
// code runs often. Pointer authentication's code is always zero here, so an
// instruction of it leaves a pointer whose bits 55 to 48 are zero as it is,
// and that is all that translated code looks at; the reference makes the
// rest. RDM and DotProd are the reference's.

// v86 translates the instructions of the extensions. done says that inst is
// one of them, or one that the reference has to run; ok and end are then
// one's.
func (t *translator) v86(inst uint32) (ok, end, done bool) {
	isa := t.e.isa
	mark, lates, flags, checked := len(t.b), len(t.late), t.flags, t.fpChecked
	rd := uint8(inst & 31)
	switch {
	case inst&0xfffff01f == 0xd503201f: // hints
		if isa&IsaPAuth == 0 || !PacHint(inst) {
			return false, false, false
		}
		ok = true
		t.pacCheck(uint8(HintReg(inst)), false)
	case inst&0xffff0000 == 0xdac10000: // pacia to autdzb, xpaci, xpacd
		op := inst >> 10 & 0x3f
		if ok = isa&IsaPAuth != 0 && op < 18 && (op < 8 || inst>>5&31 == 31); ok {
			t.pacCheck(rd, false)
		}
	case inst&0xffe0fc00 == 0x9ac03000: // pacga: zero
		if ok = isa&IsaPAuth != 0; ok {
			t.setConst(rd, 0)
		}
	case inst&0xfe1f0800 == 0xd61f0800: // braa and the others
		ok = t.pacBranch(inst)
		end = ok
	case inst&0xff200400 == 0xf8200400: // ldraa, ldrab
		w, plain := LdraWord(inst)
		if ok = isa&IsaPAuth != 0 && plain; ok {
			t.pacCheck(uint8(inst>>5&31), true)
			m, _ := DecodeMem(w)
			ok = t.memV86(w, m, lates)
		}
	case isLDAPR(inst):
		ok = isa&IsaLRCPC != 0 && t.atomic(ldaprWord(inst))
	case inst&0x3f200c00 == 0x19000000: // ldapur, stlur
		w, plain := RcpcWord(inst)
		if ok = isa&IsaLRCPC2 != 0 && plain; ok {
			m, _ := DecodeMem(w)
			if size := inst >> 30; size != 0 {
				// Misaligned is the reference's, which knows LSE2.
				t.load(true, rax, m.Base, true)
				t.lea(true, rax, xm(rax, int32(m.Disp)))
				t.raw(0xa8, byte(1)<<size-1) // test al, bytes-1
				t.flags = false
				t.late = append(t.late, late{kind: lateStep, at: t.jcc(ccNE), k: t.n, pc: t.pc})
			}
			ok = t.memV86(w, m, lates)
			if ok && t.e.shared && inst>>22&3 == 0 {
				// STLUR among several CPUs: as STLR, in memory before
				// a load that acquires after it reads. LDAPUR is a
				// plain load, as on this host every load acquires.
				t.flags = false
				t.raw(0xf0, 0x83, 0x0c, 0x24, 0x00) // lock or dword [rsp], 0
			}
		}
	case inst == 0xd500401f: // cfinv: the host's carry is its inverse
		if ok = isa&isaFlagM != 0; ok {
			at := slot(slotFlags)
			at.disp++
			t.ins(0, false, 6, at, 0x80) // xor byte [flags+1], 1
			t.raw(1)
			t.flags = false
		}
	case inst == 0xd500403f, inst == 0xd500405f: // xaflag, axflag
		if ok = isa&isaFlagM2 != 0; ok {
			t.convertFlags(inst == 0xd500403f)
		}
	case inst&0xffe07c10 == 0xba000400: // rmif
		if ok = isa&isaFlagM != 0; ok {
			t.rmif(inst)
		}
	case inst&0xffffbc1f == 0x3a00080d: // setf8, setf16
		if ok = isa&isaFlagM != 0; ok {
			t.setf(inst)
		}
	case inst == 0xd50330ff: // sb: nothing on one CPU
		ok = isa&isaSB != 0
	case inst&^31 == 0xd50b7c20, inst&^31 == 0xd50b7d20: // dc cvap, dc cvadp: as dc cvac
		if isa&isaDPB != 0 && (inst&^31 == 0xd50b7c20 || isa&isaDPB2 != 0) {
			ok, _ = t.branch(0xd50b7a20 | inst&31)
		}
	case inst&^0x100 == 0xd503405f: // msr dit, #imm
		if ok = isa&isaDIT != 0; ok {
			t.movImm(false, xm(xRegs, regPSTATE), int32(inst>>8&1)<<24)
		}
	case inst&^0x20001f == 0xd51b42a0: // msr dit, xt; mrs xt, dit
		if ok = isa&isaDIT != 0; ok {
			if inst>>21&1 != 0 {
				t.mov(false, rax, xm(xRegs, regPSTATE))
				t.aluImm(xAnd, false, xr(rax), pstateDIT)
				t.store(rd, false, rax)
			} else {
				t.load(false, rax, rd, false)
				t.aluImm(xAnd, false, xr(rax), pstateDIT)
				t.movTo(false, xm(xRegs, regPSTATE), rax)
			}
		}
	case isRDMDot(inst):
	default:
		return false, false, false
	}
	if !ok {
		t.b, t.late, t.flags, t.fpChecked, end = t.b[:mark], t.late[:lates], flags, checked, false
	}
	return ok, end, true
}

// memV86 is mem for a load or store that stands for another instruction:
// one that spans two pages is made by the engine, as the other's is.
func (t *translator) memV86(w uint32, m memOp, lates int) bool {
	if !t.mem(w, m) {
		return false
	}
	for i := lates; i < len(t.late); i++ {
		t.late[i].after = len(t.b)
	}
	return true
}

// pacCheck leaves the instruction to the reference unless the pointer in
// guest register g has zeros in bits 55 to 48. Register 31 is the stack
// pointer if sp, else zero, which needs no check.
func (t *translator) pacCheck(g uint8, sp bool) {
	o := gsp
	switch {
	case g != 31:
		o = gx(g)
	case !sp:
		return
	}
	if o.mem {
		o.disp += 6
		t.ins(0, false, 7, o, 0x80) // cmp byte [o+6], 0
		t.raw(0)
		t.flags = false
	} else {
		t.mov(true, rax, o)
		t.shift(xShr, true, xr(rax), 48)
		t.aluImm(xAnd, false, xr(rax), 0xff)
	}
	t.late = append(t.late, late{kind: lateStep, at: t.jcc(ccNE), k: t.n, pc: t.pc})
}

// pacBranch translates BRAA, BLRAA, RETAA and the others as BR, BLR and RET
// of a target that authenticates as it is.
func (t *translator) pacBranch(inst uint32) bool {
	rn := uint8(inst >> 5 & 31)
	switch {
	case t.e.isa&IsaPAuth == 0:
		return false
	case inst&0xfffff800 == 0xd71f0800, inst&0xfffff800 == 0xd73f0800: // braa, blraa
	case inst&0xfffff81f == 0xd61f081f, inst&0xfffff81f == 0xd63f081f: // braaz, blraaz
	case inst&0xfffffbff == 0xd65f0bff: // retaa
		rn = 30
	default:
		return false
	}
	t.load(true, rax, rn, false)
	t.mov(true, rcx, xr(rax))
	t.shift(xShr, true, xr(rcx), 48)
	t.aluImm(xAnd, false, xr(rcx), 0xff)
	t.late = append(t.late, late{kind: lateStep, at: t.jcc(ccNE), k: t.n, pc: t.pc})
	if inst>>21&1 != 0 {
		t.setPC(30, t.pc+4)
	}
	t.n++
	t.probe()
	return true
}

// The flags in slotFlags, as host_amd64.go keeps them: N in bit 15, Z in
// bit 14, C inverted in bit 8, V in bit 0, and bit 9 set.

// convertFlags translates XAFLAG (xa) or AXFLAG.
func (t *translator) convertFlags(xa bool) {
	t.movzx16(rax, slot(slotFlags))
	if xa {
		// n = v' and the inverse of c' = nc and not z; z' = z and c;
		// v' = nc and z.
		t.mov(false, rcx, xr(rax))
		t.shift(xShr, false, xr(rcx), 14)
		t.aluImm(xAnd, false, xr(rcx), 1) // z
		t.mov(false, rdx, xr(rax))
		t.shift(xShr, false, xr(rdx), 8)
		t.aluImm(xAnd, false, xr(rdx), 1) // nc
		t.mov(false, rax, xr(rcx))
		t.alu(xAnd, false, rax, xr(rdx)) // v'
		t.mov(false, rsi, xr(rdx))
		t.aluImm(xXor, false, xr(rsi), 1)
		t.alu(xAnd, false, rsi, xr(rcx))
		t.shift(xShl, false, xr(rsi), 14)
		t.alu(xOr, false, rax, xr(rsi)) // z'
		t.aluImm(xXor, false, xr(rcx), 1)
		t.alu(xAnd, false, rcx, xr(rdx)) // nc and not z
		t.mov(false, rdx, xr(rcx))
		t.shift(xShl, false, xr(rdx), 15)
		t.alu(xOr, false, rax, xr(rdx)) // n'
		t.shift(xShl, false, xr(rcx), 8)
		t.alu(xOr, false, rax, xr(rcx)) // the inverse of c'
		t.aluImm(xOr, false, xr(rax), 0x200)
	} else {
		// z |= v; the inverse of c |= v; n and v are clear.
		t.mov(false, rcx, xr(rax))
		t.aluImm(xAnd, false, xr(rcx), 1)
		t.mov(false, rdx, xr(rcx))
		t.shift(xShl, false, xr(rdx), 14)
		t.alu(xOr, false, rax, xr(rdx))
		t.shift(xShl, false, xr(rcx), 8)
		t.alu(xOr, false, rax, xr(rcx))
		t.aluImm(xAnd, false, xr(rax), 0x4300)
	}
	t.mov16To(slot(slotFlags), rax)
}

// rmif translates RMIF: the low four bits of the register rotated right
// become the flags that the mask selects.
func (t *translator) rmif(inst uint32) {
	sel := inst & 15
	t.load(true, rcx, uint8(inst>>5&31), false)
	t.shift(xRor, true, xr(rcx), uint8(inst>>15&63))
	t.movzx16(rax, slot(slotFlags))
	clearBits := int32(0)
	for _, f := range [...]struct{ sel, at uint32 }{{8, 0x8000}, {4, 0x4000}, {2, 0x100}, {1, 1}} {
		if sel&f.sel != 0 {
			clearBits |= int32(f.at)
		}
	}
	t.aluImm(xAnd, false, xr(rax), ^clearBits)
	if sel&8 != 0 { // n: bit 3 to 15
		t.mov(false, rdx, xr(rcx))
		t.aluImm(xAnd, false, xr(rdx), 8)
		t.shift(xShl, false, xr(rdx), 12)
		t.alu(xOr, false, rax, xr(rdx))
	}
	if sel&4 != 0 { // z: bit 2 to 14
		t.mov(false, rdx, xr(rcx))
		t.aluImm(xAnd, false, xr(rdx), 4)
		t.shift(xShl, false, xr(rdx), 12)
		t.alu(xOr, false, rax, xr(rdx))
	}
	if sel&2 != 0 { // c: bit 1, inverted, to 8
		t.mov(false, rdx, xr(rcx))
		t.not(false, xr(rdx))
		t.aluImm(xAnd, false, xr(rdx), 2)
		t.shift(xShl, false, xr(rdx), 7)
		t.alu(xOr, false, rax, xr(rdx))
	}
	if sel&1 != 0 { // v: bit 0
		t.mov(false, rdx, xr(rcx))
		t.aluImm(xAnd, false, xr(rdx), 1)
		t.alu(xOr, false, rax, xr(rdx))
	}
	t.mov16To(slot(slotFlags), rax)
}

// setf translates SETF8 and SETF16: N is the top bit of the byte or
// halfword, Z says that it is zero, V that it overflowed from the bit above,
// and C stays.
func (t *translator) setf(inst uint32) {
	msb := uint8(7 + 8*(inst>>14&1))
	t.load(false, rcx, uint8(inst>>5&31), false)
	t.movzx16(rax, slot(slotFlags))
	t.aluImm(xAnd, false, xr(rax), 0x300)
	t.mov(false, rdx, xr(rcx))
	t.shift(xShr, false, xr(rdx), msb)
	t.aluImm(xAnd, false, xr(rdx), 1)
	t.shift(xShl, false, xr(rdx), 15)
	t.alu(xOr, false, rax, xr(rdx))   // n
	t.ins(0, false, 0, xr(rcx), 0xf7) // test ecx, low bits
	t.imm32(int32(mask(uint32(msb) + 1)))
	t.raw(0x0f, 0x94, 0xc2) // setz dl
	t.movzx8(rdx, xr(rdx))
	t.shift(xShl, false, xr(rdx), 14)
	t.alu(xOr, false, rax, xr(rdx)) // z
	t.mov(false, rdx, xr(rcx))
	t.shift(xShr, false, xr(rdx), msb)
	t.mov(false, rsi, xr(rdx))
	t.shift(xShr, false, xr(rsi), 1)
	t.alu(xXor, false, rdx, xr(rsi))
	t.aluImm(xAnd, false, xr(rdx), 1)
	t.alu(xOr, false, rax, xr(rdx)) // v
	t.mov16To(slot(slotFlags), rax)
	t.flags = false
}

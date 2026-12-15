//go:build arm64 || amd64

package kernel

import (
	"encoding/binary"
	"fmt"
	"io"
	"strings"
)

// A mark is where the code of an instruction of the body begins: pc in the
// body (-1 for the end of the function, where its epilogue is), pos in the
// machine's code.
type mark struct{ pc, pos int }

// Disassemble writes the machine code that function fn compiles to, for a
// memory of size bytes, with each instruction of the body above the code
// that it became. It is for looking at what the compiler makes; the code
// is that of the function alone, so its calls are not linked: they name
// their targets instead.
func (m *Module) Disassemble(w io.Writer, fn int, size uint64) error {
	if fn < m.ImportedFuncs || fn >= len(m.Funcs) {
		return fmt.Errorf("kernel: no function %d of the module's own", fn)
	}
	c := newCompiler(m, size, false)
	c.trace = true
	entry := c.function(fn)
	if c.err != nil {
		return c.err
	}
	code, unit := c.bytes()
	body := m.Codes[fn-m.ImportedFuncs].Body
	ft := m.Types[m.Funcs[fn]]
	fmt.Fprintf(w, "function %d %s %v -> %v: %d bytes of body, %d of code, %d locals pinned\n",
		fn, m.FuncName(fn), ft.Params, ft.Results, len(body), len(code), c.npin)
	if entry != 0 {
		fmt.Fprintf(w, "  no frame: entered at %x, past the prologue\n", entry*unit)
	}
	targets := map[int]string{}
	for _, f := range c.calls {
		switch {
		case f.target == stubCopy:
			targets[f.pos*unit] = "memory.copy"
		case f.target == stubFill:
			targets[f.pos*unit] = "memory.fill"
		case f.target <= stubOwn:
			targets[f.pos*unit] = fmt.Sprintf("runtime %d", stubOwn-f.target)
		default:
			targets[f.pos*unit] = fmt.Sprintf("%d %s", f.target, m.FuncName(f.target))
		}
	}
	at := 0
	text := func(to int) {
		for at < to {
			s, n := disasm(code[at:], uint64(at))
			if n <= 0 {
				n = unit
				s = fmt.Sprintf(".word %x", code[at:at+n])
			}
			if t, ok := targets[at]; ok {
				s += "\t; " + t
			} else if t, ok := targets[at+n-4]; ok && unit == 1 {
				s += "\t; " + t
			}
			fmt.Fprintf(w, "\t%5x  %s\n", at, s)
			at += n
		}
	}
	fmt.Fprintln(w, "  (entry)")
	for i, mk := range c.ops {
		text(mk.pos * unit)
		if mk.pc < 0 {
			fmt.Fprintln(w, "  (end)")
			continue
		}
		end := len(body)
		if i+1 < len(c.ops) && c.ops[i+1].pc > mk.pc {
			end = c.ops[i+1].pc
		}
		fmt.Fprintf(w, "  %5d  %s\n", mk.pc, opText(body[mk.pc:end]))
	}
	text(len(code))
	return nil
}

// FuncIndex is the function that the name section names name, or -1.
func (m *Module) FuncIndex(name string) int {
	for fn := m.ImportedFuncs; fn < len(m.Funcs); fn++ {
		if m.FuncName(fn) == name {
			return fn
		}
	}
	return -1
}

// opNames are the names of the instructions of one byte.
var opNames = map[byte]string{
	0x00: "unreachable", 0x01: "nop", 0x02: "block", 0x03: "loop", 0x04: "if", 0x05: "else", 0x0b: "end",
	0x0c: "br", 0x0d: "br_if", 0x0e: "br_table", 0x0f: "return", 0x10: "call", 0x11: "call_indirect",
	0x12: "return_call", 0x13: "return_call_indirect", 0x1a: "drop", 0x1b: "select", 0x1c: "select t",
	0x20: "local.get", 0x21: "local.set", 0x22: "local.tee", 0x23: "global.get", 0x24: "global.set",
	0x28: "i32.load", 0x29: "i64.load", 0x2a: "f32.load", 0x2b: "f64.load", 0x2c: "i32.load8_s", 0x2d: "i32.load8_u",
	0x2e: "i32.load16_s", 0x2f: "i32.load16_u", 0x30: "i64.load8_s", 0x31: "i64.load8_u", 0x32: "i64.load16_s",
	0x33: "i64.load16_u", 0x34: "i64.load32_s", 0x35: "i64.load32_u", 0x36: "i32.store", 0x37: "i64.store",
	0x38: "f32.store", 0x39: "f64.store", 0x3a: "i32.store8", 0x3b: "i32.store16", 0x3c: "i64.store8",
	0x3d: "i64.store16", 0x3e: "i64.store32", 0x3f: "memory.size", 0x40: "memory.grow",
	0x41: "i32.const", 0x42: "i64.const", 0x43: "f32.const", 0x44: "f64.const",
	0x45: "i32.eqz", 0x46: "i32.eq", 0x47: "i32.ne", 0x48: "i32.lt_s", 0x49: "i32.lt_u", 0x4a: "i32.gt_s",
	0x4b: "i32.gt_u", 0x4c: "i32.le_s", 0x4d: "i32.le_u", 0x4e: "i32.ge_s", 0x4f: "i32.ge_u",
	0x50: "i64.eqz", 0x51: "i64.eq", 0x52: "i64.ne", 0x53: "i64.lt_s", 0x54: "i64.lt_u", 0x55: "i64.gt_s",
	0x56: "i64.gt_u", 0x57: "i64.le_s", 0x58: "i64.le_u", 0x59: "i64.ge_s", 0x5a: "i64.ge_u",
	0x5b: "f32.eq", 0x5c: "f32.ne", 0x5d: "f32.lt", 0x5e: "f32.gt", 0x5f: "f32.le", 0x60: "f32.ge",
	0x61: "f64.eq", 0x62: "f64.ne", 0x63: "f64.lt", 0x64: "f64.gt", 0x65: "f64.le", 0x66: "f64.ge",
	0x67: "i32.clz", 0x68: "i32.ctz", 0x69: "i32.popcnt", 0x6a: "i32.add", 0x6b: "i32.sub", 0x6c: "i32.mul",
	0x6d: "i32.div_s", 0x6e: "i32.div_u", 0x6f: "i32.rem_s", 0x70: "i32.rem_u", 0x71: "i32.and", 0x72: "i32.or",
	0x73: "i32.xor", 0x74: "i32.shl", 0x75: "i32.shr_s", 0x76: "i32.shr_u", 0x77: "i32.rotl", 0x78: "i32.rotr",
	0x79: "i64.clz", 0x7a: "i64.ctz", 0x7b: "i64.popcnt", 0x7c: "i64.add", 0x7d: "i64.sub", 0x7e: "i64.mul",
	0x7f: "i64.div_s", 0x80: "i64.div_u", 0x81: "i64.rem_s", 0x82: "i64.rem_u", 0x83: "i64.and", 0x84: "i64.or",
	0x85: "i64.xor", 0x86: "i64.shl", 0x87: "i64.shr_s", 0x88: "i64.shr_u", 0x89: "i64.rotl", 0x8a: "i64.rotr",
	0x8b: "f32.abs", 0x8c: "f32.neg", 0x8d: "f32.ceil", 0x8e: "f32.floor", 0x8f: "f32.trunc", 0x90: "f32.nearest",
	0x91: "f32.sqrt", 0x92: "f32.add", 0x93: "f32.sub", 0x94: "f32.mul", 0x95: "f32.div", 0x96: "f32.min",
	0x97: "f32.max", 0x98: "f32.copysign", 0x99: "f64.abs", 0x9a: "f64.neg", 0x9b: "f64.ceil", 0x9c: "f64.floor",
	0x9d: "f64.trunc", 0x9e: "f64.nearest", 0x9f: "f64.sqrt", 0xa0: "f64.add", 0xa1: "f64.sub", 0xa2: "f64.mul",
	0xa3: "f64.div", 0xa4: "f64.min", 0xa5: "f64.max", 0xa6: "f64.copysign", 0xa7: "i32.wrap_i64",
	0xa8: "i32.trunc_f32_s", 0xa9: "i32.trunc_f32_u", 0xaa: "i32.trunc_f64_s", 0xab: "i32.trunc_f64_u",
	0xac: "i64.extend_i32_s", 0xad: "i64.extend_i32_u", 0xae: "i64.trunc_f32_s", 0xaf: "i64.trunc_f32_u",
	0xb0: "i64.trunc_f64_s", 0xb1: "i64.trunc_f64_u", 0xb2: "f32.convert_i32_s", 0xb3: "f32.convert_i32_u",
	0xb4: "f32.convert_i64_s", 0xb5: "f32.convert_i64_u", 0xb6: "f32.demote_f64", 0xb7: "f64.convert_i32_s",
	0xb8: "f64.convert_i32_u", 0xb9: "f64.convert_i64_s", 0xba: "f64.convert_i64_u", 0xbb: "f64.promote_f32",
	0xbc: "i32.reinterpret_f32", 0xbd: "i64.reinterpret_f64", 0xbe: "f32.reinterpret_i32",
	0xbf: "f64.reinterpret_i64", 0xc0: "i32.extend8_s", 0xc1: "i32.extend16_s", 0xc2: "i64.extend8_s",
	0xc3: "i64.extend16_s", 0xc4: "i64.extend32_s",
	0xfc: "misc", 0xfd: "simd", 0xfe: "atomic",
}

// opText is an instruction of the body: its name, and its immediates as
// the numbers that they are.
func opText(b []byte) string {
	name, ok := opNames[b[0]]
	if !ok {
		name = fmt.Sprintf("op %#x", b[0])
	}
	var s strings.Builder
	s.WriteString(name)
	rest := b[1:]
	switch b[0] {
	case 0x41, 0x42: // signed
		v, _ := binary.Varint(zigzag(rest))
		fmt.Fprintf(&s, " %d", v)
		return s.String()
	case 0x43, 0x44:
		fmt.Fprintf(&s, " %x", rest)
		return s.String()
	}
	for len(rest) > 0 {
		v, n := binary.Uvarint(rest)
		if n <= 0 {
			break
		}
		fmt.Fprintf(&s, " %d", v)
		rest = rest[n:]
	}
	return s.String()
}

// zigzag turns a signed LEB128 number into the zigzag form that
// binary.Varint reads.
func zigzag(b []byte) []byte {
	var v int64
	shift := uint(0)
	for _, c := range b {
		v |= int64(c&0x7f) << shift
		shift += 7
		if c&0x80 == 0 {
			if shift < 64 && c&0x40 != 0 {
				v |= -1 << shift
			}
			break
		}
	}
	return binary.AppendVarint(nil, v)
}

package wasm

// The encoder writes WebAssembly modules: enough of the format for the
// translators that turn guest code into WebAssembly, which a browser then
// compiles. A Module collects types, imports, functions and exports; Code
// is the body of a function, written an instruction at a time.

import (
	"encoding/binary"
	"math"
)

// Value types.
const (
	I32     byte = 0x7f
	I64     byte = 0x7e
	F32     byte = 0x7d
	F64     byte = 0x7c
	V128    byte = 0x7b
	FuncRef byte = 0x70
)

// Kinds of imports and exports.
const (
	KindFunc   byte = 0
	KindTable  byte = 1
	KindMemory byte = 2
	KindGlobal byte = 3
)

// A Module is a WebAssembly module being written. Its imports come before
// its functions: a function's index counts the imported functions first.
type Module struct {
	types   [][]byte
	imports []byte
	nImport int
	funcs   []uint32 // the type of each defined function
	codes   [][]byte
	exports []byte
	nExport int
	data    [][]byte // active segments
	nFuncs  uint32   // imported functions
}

// Type returns the index of the function type with these parameters and
// results, adding it if it is new.
func (m *Module) Type(params, results []byte) uint32 {
	t := []byte{0x60}
	t = appendVec(t, params)
	t = appendVec(t, results)
	for i, u := range m.types {
		if string(u) == string(t) {
			return uint32(i)
		}
	}
	m.types = append(m.types, t)
	return uint32(len(m.types) - 1)
}

func appendVec(b, items []byte) []byte {
	b = binary.AppendUvarint(b, uint64(len(items)))
	return append(b, items...)
}

func appendName(b []byte, s string) []byte {
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}

func (m *Module) importHead(mod, name string, kind byte) {
	m.imports = appendName(m.imports, mod)
	m.imports = appendName(m.imports, name)
	m.imports = append(m.imports, kind)
	m.nImport++
}

// ImportFunc imports a function of type typ and returns its index.
func (m *Module) ImportFunc(mod, name string, typ uint32) uint32 {
	m.importHead(mod, name, KindFunc)
	m.imports = binary.AppendUvarint(m.imports, uint64(typ))
	m.nFuncs++
	return m.nFuncs - 1
}

// ImportMemory imports a memory of at least min pages. The first one
// imported is memory 0, the next memory 1.
func (m *Module) ImportMemory(mod, name string, min uint32) {
	m.importHead(mod, name, KindMemory)
	m.imports = append(m.imports, 0)
	m.imports = binary.AppendUvarint(m.imports, uint64(min))
}

// ImportTable imports a table of functions of at least min elements.
func (m *Module) ImportTable(mod, name string, min uint32) {
	m.importHead(mod, name, KindTable)
	m.imports = append(m.imports, FuncRef, 0)
	m.imports = binary.AppendUvarint(m.imports, uint64(min))
}

// Func adds a function of type typ whose locals (after its parameters) are
// locals and whose body is code, which ends with End. It returns the
// function's index. The module keeps code until Bytes.
func (m *Module) Func(typ uint32, locals []byte, code *Code) uint32 {
	var head []byte
	// Runs of locals of one type.
	var runs [][2]uint32
	for _, t := range locals {
		if n := len(runs); n > 0 && runs[n-1][1] == uint32(t) {
			runs[n-1][0]++
		} else {
			runs = append(runs, [2]uint32{1, uint32(t)})
		}
	}
	head = binary.AppendUvarint(head, uint64(len(runs)))
	for _, r := range runs {
		head = binary.AppendUvarint(head, uint64(r[0]))
		head = append(head, byte(r[1]))
	}
	m.funcs = append(m.funcs, typ)
	m.codes = append(m.codes, head, code.b)
	return m.nFuncs + uint32(len(m.funcs)) - 1
}

// Export exports the thing of kind at index under name.
func (m *Module) Export(name string, kind byte, index uint32) {
	m.exports = appendName(m.exports, name)
	m.exports = append(m.exports, kind)
	m.exports = binary.AppendUvarint(m.exports, uint64(index))
	m.nExport++
}

// Data puts bytes at offset of memory mem when the module is instantiated.
func (m *Module) Data(mem, offset uint32, bytes []byte) {
	var seg []byte
	if mem == 0 {
		seg = append(seg, 0)
	} else {
		seg = append(seg, 2)
		seg = binary.AppendUvarint(seg, uint64(mem))
	}
	seg = append(seg, 0x41) // i32.const offset
	for v := int64(offset); ; {
		b := byte(v & 0x7f)
		v >>= 7
		if v == 0 && b&0x40 == 0 {
			seg = append(seg, b)
			break
		}
		seg = append(seg, b|0x80)
	}
	seg = append(seg, 0x0b)
	seg = appendVec(seg, bytes)
	m.data = append(m.data, seg)
}

// Bytes returns the module's binary form.
func (m *Module) Bytes() []byte {
	size := 64 + len(m.imports) + len(m.exports) + 8*len(m.funcs)
	for _, t := range m.types {
		size += len(t)
	}
	for _, c := range m.codes {
		size += len(c) + 5
	}
	for _, d := range m.data {
		size += len(d)
	}
	out := make([]byte, 0, size)
	out = append(out, 0, 'a', 's', 'm', 1, 0, 0, 0)
	section := func(id byte, count int, body func()) {
		out = append(out, id, 0, 0, 0, 0, 0)
		start := len(out)
		out = binary.AppendUvarint(out, uint64(count))
		body()
		putSize(out[start-5:start], len(out)-start)
	}
	if len(m.types) > 0 {
		section(1, len(m.types), func() {
			for _, t := range m.types {
				out = append(out, t...)
			}
		})
	}
	if m.nImport > 0 {
		section(2, m.nImport, func() { out = append(out, m.imports...) })
	}
	if len(m.funcs) > 0 {
		section(3, len(m.funcs), func() {
			for _, t := range m.funcs {
				out = binary.AppendUvarint(out, uint64(t))
			}
		})
	}
	if m.nExport > 0 {
		section(7, m.nExport, func() { out = append(out, m.exports...) })
	}
	if len(m.funcs) > 0 {
		section(10, len(m.funcs), func() {
			for i := 0; i < len(m.codes); i += 2 {
				head, body := m.codes[i], m.codes[i+1]
				out = binary.AppendUvarint(out, uint64(len(head)+len(body)))
				out = append(out, head...)
				out = append(out, body...)
			}
		})
	}
	if len(m.data) > 0 {
		section(11, len(m.data), func() {
			for _, d := range m.data {
				out = append(out, d...)
			}
		})
	}
	return out
}

// putSize writes n as a LEB128 of exactly five bytes.
func putSize(b []byte, n int) {
	for i := range 4 {
		b[i] = byte(n>>(7*i))&0x7f | 0x80
	}
	b[4] = byte(n >> 28 & 0x7f)
}

// Code is the body of a function.
type Code struct {
	b     []byte
	depth int // blocks, loops and ifs open
}

// Depth is how many blocks, loops and ifs are open: a branch from here to
// the outermost of them is Br(Depth()-1).
func (c *Code) Depth() int { return c.depth }

// Truncate forgets what was written after the first n bytes, where depth
// blocks were open.
func (c *Code) Truncate(n, depth int) { c.b, c.depth = c.b[:n], depth }

// Len is how many bytes the code has.
func (c *Code) Len() int { return len(c.b) }

// Bytes is the code so far, which the next instruction may change.
func (c *Code) Bytes() []byte { return c.b }

// Append appends the code of o.
func (c *Code) Append(o *Code) { c.b = append(c.b, o.b...) }

// I64ConstFixed pushes an i64 of 0 to 8191 that PatchFixed may change
// later, and returns where it is.
func (c *Code) I64ConstFixed(v int64) int {
	c.b = append(c.b, 0x42, 0, 0)
	c.PatchFixed(len(c.b)-2, v)
	return len(c.b) - 2
}

// PatchFixed changes the constant at at, which I64ConstFixed returned.
func (c *Code) PatchFixed(at int, v int64) {
	c.b[at] = byte(v&0x7f) | 0x80
	c.b[at+1] = byte(v >> 7 & 0x3f)
}

// Op appends opcodes and immediates as they are.
func (c *Code) Op(b ...byte) { c.b = append(c.b, b...) }

func (c *Code) u32(v uint32) {
	if v < 0x80 {
		c.b = append(c.b, byte(v))
		return
	}
	c.b = binary.AppendUvarint(c.b, uint64(v))
}

// Grow makes room for n more bytes.
func (c *Code) Grow(n int) {
	if cap(c.b)-len(c.b) < n {
		b := make([]byte, len(c.b), len(c.b)+n)
		copy(b, c.b)
		c.b = b
	}
}

func (c *Code) s64(v int64) {
	if -64 <= v && v < 64 {
		c.b = append(c.b, byte(v)&0x7f)
		return
	}
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v == 0 && b&0x40 == 0 || v == -1 && b&0x40 != 0 {
			c.b = append(c.b, b)
			return
		}
		c.b = append(c.b, b|0x80)
	}
}

// Block types.
const (
	Void byte = 0x40
)

func (c *Code) Block(t byte)      { c.b = append(c.b, 0x02, t); c.depth++ }
func (c *Code) Loop(t byte)       { c.b = append(c.b, 0x03, t); c.depth++ }
func (c *Code) If(t byte)         { c.b = append(c.b, 0x04, t); c.depth++ }
func (c *Code) Else()             { c.b = append(c.b, 0x05) }
func (c *Code) End()              { c.b = append(c.b, 0x0b); c.depth-- }
func (c *Code) Br(depth uint32)   { c.b = append(c.b, 0x0c); c.u32(depth) }
func (c *Code) BrIf(depth uint32) { c.b = append(c.b, 0x0d); c.u32(depth) }
func (c *Code) Return()           { c.b = append(c.b, 0x0f) }
func (c *Code) Call(f uint32)     { c.b = append(c.b, 0x10); c.u32(f) }
func (c *Code) Drop()             { c.b = append(c.b, 0x1a) }
func (c *Code) Select()           { c.b = append(c.b, 0x1b) }
func (c *Code) Unreachable()      { c.b = append(c.b, 0x00) }
func (c *Code) LocalGet(i uint32) { c.b = append(c.b, 0x20); c.u32(i) }
func (c *Code) LocalSet(i uint32) { c.b = append(c.b, 0x21); c.u32(i) }
func (c *Code) LocalTee(i uint32) { c.b = append(c.b, 0x22); c.u32(i) }
func (c *Code) I32Const(v int32)  { c.b = append(c.b, 0x41); c.s64(int64(v)) }
func (c *Code) I64Const(v int64)  { c.b = append(c.b, 0x42); c.s64(v) }

// F32Const and F64Const push a floating-point constant.
func (c *Code) F32Const(v float32) {
	c.b = binary.LittleEndian.AppendUint32(append(c.b, 0x43), math.Float32bits(v))
}

func (c *Code) F64Const(v float64) {
	c.b = binary.LittleEndian.AppendUint64(append(c.b, 0x44), math.Float64bits(v))
}

// TruncSat emits a saturating truncation of a float to an integer, op of
// the TruncSat constants.
func (c *Code) TruncSat(op uint32) { c.b = append(c.b, 0xfc); c.u32(op) }
func (c *Code) BrTable(t []uint32, def uint32) {
	c.b = append(c.b, 0x0e)
	c.u32(uint32(len(t)))
	for _, d := range t {
		c.u32(d)
	}
	c.u32(def)
}

// CallIndirect calls the function of type typ at the index on the stack in
// table 0.
func (c *Code) CallIndirect(typ uint32) { c.b = append(c.b, 0x11); c.u32(typ); c.b = append(c.b, 0) }

// ReturnCallIndirect is CallIndirect as a tail call: the function returns
// what the one it calls returns.
// ReturnCall is a tail call of function f.
func (c *Code) ReturnCall(f uint32) { c.b = append(c.b, 0x12); c.u32(f) }

func (c *Code) ReturnCallIndirect(typ uint32) {
	c.b = append(c.b, 0x13)
	c.u32(typ)
	c.b = append(c.b, 0)
}

// Memory instructions: op is the opcode, mem the memory, align the log2
// of the alignment that the access usually has, and off the offset.
func (c *Code) Mem(op byte, mem uint32, align uint32, off uint32) {
	c.b = append(c.b, op)
	if mem != 0 {
		c.u32(align | 0x40)
		c.u32(mem)
	} else {
		c.u32(align)
	}
	c.u32(off)
}

// Loads and stores.
const (
	I32Load    = 0x28
	I64Load    = 0x29
	I32Load8S  = 0x2c
	I32Load8U  = 0x2d
	I32Load16S = 0x2e
	I32Load16U = 0x2f
	I64Load8S  = 0x30
	I64Load8U  = 0x31
	I64Load16S = 0x32
	I64Load16U = 0x33
	I64Load32S = 0x34
	I64Load32U = 0x35
	I32Store   = 0x36
	I64Store   = 0x37
	I32Store8  = 0x3a
	I32Store16 = 0x3b
	I64Store8  = 0x3c
	I64Store16 = 0x3d
	I64Store32 = 0x3e
	F32Load    = 0x2a
	F64Load    = 0x2b
	F32Store   = 0x38
	F64Store   = 0x39
)

// Floating point: the comparisons, which push an i32, and the arithmetic.
// An operation of f64 is the one of f32 plus F64Delta, but for the
// comparisons, plus F64CmpDelta.
const (
	F32Eq       = 0x5b
	F32Ne       = 0x5c
	F32Lt       = 0x5d
	F32Gt       = 0x5e
	F32Le       = 0x5f
	F32Ge       = 0x60
	F64CmpDelta = 6
	F32Abs      = 0x8b
	F32Neg      = 0x8c
	F32Ceil     = 0x8d
	F32Floor    = 0x8e
	F32Trunc    = 0x8f
	F32Nearest  = 0x90
	F32Sqrt     = 0x91
	F32Add      = 0x92
	F32Sub      = 0x93
	F32Mul      = 0x94
	F32Div      = 0x95
	F32Min      = 0x96
	F32Max      = 0x97
	F32Copysign = 0x98
	F64Delta    = 0x0e

	F32ConvertI32S    = 0xb2
	F32ConvertI32U    = 0xb3
	F32ConvertI64S    = 0xb4
	F32ConvertI64U    = 0xb5
	F32DemoteF64      = 0xb6
	F64ConvertI32S    = 0xb7
	F64ConvertI32U    = 0xb8
	F64ConvertI64S    = 0xb9
	F64ConvertI64U    = 0xba
	F64PromoteF32     = 0xbb
	I32ReinterpretF32 = 0xbc
	I64ReinterpretF64 = 0xbd
	F32ReinterpretI32 = 0xbe
	F64ReinterpretI64 = 0xbf

	// TruncSat: to i32 (+0) or i64 (+4), from f32 (+0) or f64 (+2),
	// signed (+0) or not (+1).
	I32TruncSatF32S = 0
	I64TruncSatF32S = 4
)

// SIMD loads and stores of 128 bits.
func (c *Code) V128Load(mem, off uint32)  { c.b = append(c.b, 0xfd); c.Mem(0, mem, 0, off) }
func (c *Code) V128Store(mem, off uint32) { c.b = append(c.b, 0xfd); c.Mem(11, mem, 0, off) }

// SIMDMem emits the SIMD load or store op (after the 0xfd prefix), of
// memory mem, with the log2 of its usual alignment and the offset.
func (c *Code) SIMDMem(op byte, mem, align, off uint32) {
	c.b = append(c.b, 0xfd)
	c.Mem(op, mem, align, off)
}

// SIMD loads of part of a vector: of 64 bits extended to lanes of twice
// the size (signed, +1 unsigned), and of 32 or 64 bits with zeros above.
const (
	V128Load8x8S  = 1
	V128Load16x4S = 3
	V128Load32x2S = 5
	V128Load32Z   = 0x5c
	V128Load64Z   = 0x5d
)

// SIMD emits the SIMD instruction op (after the 0xfd prefix), which has no
// immediates.
func (c *Code) SIMD(op uint32) { c.b = append(c.b, 0xfd); c.u32(op) }

// SIMDLane emits the SIMD instruction op with a lane index.
func (c *Code) SIMDLane(op uint32, lane byte) { c.SIMD(op); c.b = append(c.b, lane) }

// Shuffle is i8x16.shuffle: of the 32 bytes of the two vectors on the
// stack, those that lanes names.
func (c *Code) Shuffle(lanes [16]byte) { c.b = append(c.b, 0xfd, 13); c.b = append(c.b, lanes[:]...) }

// V128Const pushes the vector of the 16 bytes v.
func (c *Code) V128Const(v [16]byte) { c.b = append(c.b, 0xfd, 12); c.b = append(c.b, v[:]...) }

// SIMD instructions.
const (
	I8x16Swizzle = 14
	I8x16Splat   = 15
	I8x16Extract = 22 // extract_lane_u
	I8x16Replace = 23
	I8x16LtS     = 37
	I8x16Shl     = 107
	I8x16Eq      = 35
	I16x8Eq      = 45
	I32x4Eq      = 55
	V128Not      = 77
	V128And      = 78
	V128AndNot   = 79
	V128Or       = 80
	V128Xor      = 81
	I8x16Bitmask = 100
	I16x8Splat   = 0x10
	I32x4Splat   = 0x11

	I64x2Splat    = 0x12
	F32x4Splat    = 0x13
	F64x2Splat    = 0x14
	I16x8Extract  = 0x19 // extract_lane_u
	I16x8Replace  = 0x1a
	I32x4Extract  = 0x1b
	I32x4Replace  = 0x1c
	I64x2Extract  = 0x1d
	I64x2Replace  = 0x1e
	F32x4Extract  = 0x1f
	F32x4Replace  = 0x20
	F64x2Extract  = 0x21
	F64x2Replace  = 0x22
	I8x16LtU      = 0x26
	V128Bitselect = 0x52
	V128AnyTrue   = 0x53
	I8x16Popcnt   = 0x62
	I32x4AllTrue  = 0xa3
	I64x2AllTrue  = 0xc3

	// Comparisons, the sign and the arithmetic of floating point: the
	// f64x2 instruction of each is the f32x4 one + F64x2CmpDelta or +
	// F64x2Delta.
	F32x4Eq       = 0x41
	F32x4Lt       = 0x43
	F32x4Ge       = 0x46
	F64x2CmpDelta = 6
	F32x4Abs      = 0xe0
	F32x4Neg      = 0xe1
	F32x4Add      = 0xe4
	F32x4Sub      = 0xe5
	F32x4Mul      = 0xe6
	F32x4Div      = 0xe7
	F64x2Delta    = 12

	// Relaxed SIMD's multiply-adds: a*b + c, and -(a*b) + c, rounded once
	// or twice as the host has it (Features.FusedMulAdd).
	F32x4RelaxedMadd  = 0x105
	F32x4RelaxedNmadd = 0x106
	F64x2RelaxedMadd  = 0x107
	F64x2RelaxedNmadd = 0x108
)

// SIMD instructions by the size of their lanes: 8, 16, 32 and 64 bits; 0
// where there is none.
var (
	VAdd  = [4]uint32{0x6e, 0x8e, 0xae, 0xce}
	VSub  = [4]uint32{0x71, 0x91, 0xb1, 0xd1}
	VMul  = [4]uint32{0, 0x95, 0xb5, 0xd5}
	VEq   = [4]uint32{0x23, 0x2d, 0x37, 0xd6}
	VGtS  = [4]uint32{0x27, 0x31, 0x3b, 0xd9}
	VGeS  = [4]uint32{0x2b, 0x35, 0x3f, 0xdb}
	VLtS  = [4]uint32{0x25, 0x2f, 0x39, 0xd8}
	VLeS  = [4]uint32{0x29, 0x33, 0x3d, 0xda}
	VGtU  = [4]uint32{0x28, 0x32, 0x3c, 0}
	VGeU  = [4]uint32{0x2c, 0x36, 0x40, 0}
	VMinS = [4]uint32{0x76, 0x96, 0xb6, 0}
	VMinU = [4]uint32{0x77, 0x97, 0xb7, 0}
	VMaxS = [4]uint32{0x78, 0x98, 0xb8, 0}
	VMaxU = [4]uint32{0x79, 0x99, 0xb9, 0}
	VAbs  = [4]uint32{0x60, 0x80, 0xa0, 0xc0}
	VNeg  = [4]uint32{0x61, 0x81, 0xa1, 0xc1}
	VShl  = [4]uint32{0x6b, 0x8b, 0xab, 0xcb}
	VShrS = [4]uint32{0x6c, 0x8c, 0xac, 0xcc}
	VShrU = [4]uint32{0x6d, 0x8d, 0xad, 0xcd}
	// To lanes of this size from the low half's of half the size, signed;
	// +1 from the high half, +2 unsigned.
	VExtend = [4]uint32{0, 0x87, 0xa7, 0xc7}
	// The sums of pairs of lanes of half the size: signed, +1 unsigned.
	VPairs = [4]uint32{0, 0x7c, 0x7e, 0}
	// The products of lanes of half the size, of the low half, signed;
	// +1 of the high half, +2 unsigned.
	VExtMul = [4]uint32{0, 0x9c, 0xbc, 0xdc}
	// extract_lane, unsigned, and replace_lane.
	VExtract = [4]uint32{I8x16Extract, I16x8Extract, I32x4Extract, I64x2Extract}
	VReplace = [4]uint32{I8x16Replace, I16x8Replace, I32x4Replace, I64x2Replace}
)

// MemoryFill fills memory mem: destination, value and length are on the
// stack.
func (c *Code) MemoryFill(mem uint32) { c.b = append(c.b, 0xfc); c.u32(11); c.u32(mem) }

// MemoryCopy copies within or between memories: destination, source and
// length are on the stack.
func (c *Code) MemoryCopy(dst, src uint32) {
	c.b = append(c.b, 0xfc)
	c.u32(10)
	c.u32(dst)
	c.u32(src)
}

// MemorySize pushes the size of memory mem in pages.
func (c *Code) MemorySize(mem uint32) { c.b = append(c.b, 0x3f); c.u32(mem) }

// Numeric opcodes.
const (
	I32Eqz  = 0x45
	I32Eq   = 0x46
	I32Ne   = 0x47
	I32LtS  = 0x48
	I32LtU  = 0x49
	I32GtS  = 0x4a
	I32GtU  = 0x4b
	I32LeS  = 0x4c
	I32LeU  = 0x4d
	I32GeS  = 0x4e
	I32GeU  = 0x4f
	I64Eqz  = 0x50
	I64Eq   = 0x51
	I64Ne   = 0x52
	I64LtS  = 0x53
	I64LtU  = 0x54
	I64GtS  = 0x55
	I64GtU  = 0x56
	I64LeS  = 0x57
	I64LeU  = 0x58
	I64GeS  = 0x59
	I64GeU  = 0x5a
	I32Clz  = 0x67
	I32Ctz  = 0x68
	I32Popc = 0x69
	I32Add  = 0x6a
	I32Sub  = 0x6b
	I32Mul  = 0x6c
	I32DivS = 0x6d
	I32DivU = 0x6e
	I32And  = 0x71
	I32Or   = 0x72
	I32Xor  = 0x73
	I32Shl  = 0x74
	I32ShrS = 0x75
	I32ShrU = 0x76
	I32Rotl = 0x77
	I32Rotr = 0x78
	I64Clz  = 0x79
	I64Ctz  = 0x7a
	I64Popc = 0x7b
	I64Add  = 0x7c
	I64Sub  = 0x7d
	I64Mul  = 0x7e
	I64DivS = 0x7f
	I64DivU = 0x80
	I64RemS = 0x81
	I64RemU = 0x82
	I64And  = 0x83
	I64Or   = 0x84
	I64Xor  = 0x85
	I64Shl  = 0x86
	I64ShrS = 0x87
	I64ShrU = 0x88
	I64Rotl = 0x89
	I64Rotr = 0x8a

	I32WrapI64    = 0xa7
	I64ExtendI32S = 0xac
	I64ExtendI32U = 0xad
	I32Extend8S   = 0xc0
	I32Extend16S  = 0xc1
	I64Extend8S   = 0xc2
	I64Extend16S  = 0xc3
	I64Extend32S  = 0xc4
)

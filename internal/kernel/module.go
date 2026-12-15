// Package kernel runs Roomette's kernel on the host's processor: it reads
// the WebAssembly module that the kernel is, compiles it to the host's
// machine code and runs that. It covers what the kernel uses: the first
// version of the format with mutable globals, sign extension, saturating
// conversions, bulk memory, several results, one table of functions, the
// atomic instructions of threads and tail calls, and the
// vector instructions (SIMD) that a kernel built with -msimd128 has
// (vector.go). It has no exceptions.
package kernel

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
)

// A ValType is the type of a value.
type ValType byte

const (
	I32     ValType = 0x7f
	I64     ValType = 0x7e
	F32     ValType = 0x7d
	F64     ValType = 0x7c
	V128    ValType = 0x7b
	FuncRef ValType = 0x70
)

// A FuncType is the signature of a function.
type FuncType struct {
	Params, Results []ValType
}

func (t FuncType) equal(o FuncType) bool {
	return slices.Equal(t.Params, o.Params) && slices.Equal(t.Results, o.Results)
}

// The kinds of things that modules import and export.
const (
	KindFunc = iota
	KindTable
	KindMemory
	KindGlobal
)

// Limits are the size of a memory in pages or of a table in elements. Is64
// says that its addresses or indexes are 64 bits wide, and Shared that
// several instances of the module, each in a thread of its own, have it.
type Limits struct {
	Min, Max uint64
	HasMax   bool
	Is64     bool
	Shared   bool
}

// An Import is something the host provides.
type Import struct {
	Module, Name string
	Kind         byte
	Type         uint32 // KindFunc: its signature
	Limits       Limits // KindTable, KindMemory
	Global       Global // KindGlobal
}

// A Global is a variable of the module. Init is the constant it starts
// with; an imported global has none.
type Global struct {
	Type    ValType
	Mutable bool
	Init    Const
}

// A Const is a constant expression: a number, or the value of an imported
// global, or a reference to a function.
type Const struct {
	Op    byte   // the opcode: 0x41 to 0x44, 0x23, 0xd0, 0xd2
	Value uint64 // the bits of the number, or the index
}

// An Export is something the host can ask for by name.
type Export struct {
	Kind  byte
	Index uint32
}

// An Elem initialises part of a table with functions.
type Elem struct {
	Passive bool
	Offset  Const
	Funcs   []uint32 // indexes; math.MaxUint32 for a null reference
}

// A Data initialises part of the memory.
type Data struct {
	Passive bool
	Offset  Const
	Bytes   []byte
}

// A Code is the body of a function the module defines.
type Code struct {
	Locals []ValType // without the parameters
	Body   []byte    // the instructions, with their final end
}

// A Module is a decoded module. Functions, tables, memories and globals are
// numbered with the imported ones first.
type Module struct {
	Types   []FuncType
	Imports []Import
	Funcs   []uint32 // the type of every function, imported ones first
	Tables  []Limits
	Mems    []Limits
	Globals []Global
	Exports map[string]Export
	Start   int // function index, or -1
	Elems   []Elem
	Codes   []Code
	Datas   []Data
	Customs map[string][]byte

	ImportedFuncs, ImportedGlobals int

	names names
}

// A reader walks the bytes of a module. A read past the end, or of a number
// that does not fit, sets err, and what it returns then means nothing.
type reader struct {
	b   []byte
	p   int
	err error
}

func (r *reader) fail(what string) {
	if r.err == nil {
		r.err = fmt.Errorf("kernel: %s at byte %d", what, r.p)
	}
}

func (r *reader) byte() byte {
	if r.p >= len(r.b) {
		r.fail("unexpected end")
		return 0
	}
	r.p++
	return r.b[r.p-1]
}

func (r *reader) u32() uint32 {
	v, n := binary.Uvarint(r.b[min(r.p, len(r.b)):])
	if n <= 0 || n > 5 || v > math.MaxUint32 {
		r.fail("bad unsigned number")
		return 0
	}
	r.p += n
	return uint32(v)
}

func (r *reader) u64() uint64 {
	v, n := binary.Uvarint(r.b[min(r.p, len(r.b)):])
	if n <= 0 {
		r.fail("bad unsigned number")
		return 0
	}
	r.p += n
	return v
}

func (r *reader) s64() int64 {
	// encoding/binary's signed numbers are zigzag; these are two's complement.
	var result int64
	var shift uint
	for {
		b := r.byte()
		result |= int64(b&0x7f) << shift
		shift += 7
		if b&0x80 == 0 {
			if shift < 64 && b&0x40 != 0 {
				result |= -1 << shift
			}
			return result
		}
		if shift >= 70 {
			r.fail("bad signed number")
			return 0
		}
	}
}

func (r *reader) bytes(n int) []byte {
	if n < 0 || n > len(r.b)-r.p {
		r.fail("unexpected end")
		return nil
	}
	r.p += n
	return r.b[r.p-n : r.p]
}

func (r *reader) name() string { return string(r.bytes(int(r.u32()))) }

// limits reads the limits of a memory, or of a table, which is shared with
// nothing.
func (r *reader) limits(memory bool) (l Limits) {
	flags := r.byte()
	if flags&^7 != 0 || flags&2 != 0 && (!memory || flags&1 == 0) {
		r.fail("unknown kind of limits")
	}
	l.Shared, l.Is64 = flags&2 != 0, flags&4 != 0
	number := func() uint64 {
		if l.Is64 {
			return r.u64()
		}
		return uint64(r.u32())
	}
	l.Min = number()
	if flags&1 != 0 {
		l.HasMax, l.Max = true, number()
		if l.Max < l.Min {
			r.fail("maximum smaller than minimum")
		}
	}
	return
}

func (r *reader) valType() ValType {
	t := ValType(r.byte())
	switch t {
	case I32, I64, F32, F64, V128, FuncRef:
	default:
		r.fail("unknown value type")
	}
	return t
}

// globalType is the type of a global, which holds 64 bits at most.
func (r *reader) globalType() ValType {
	t := r.valType()
	if t == V128 {
		r.fail("vector global")
	}
	return t
}

func (r *reader) floatConst(op byte) (ValType, uint64) {
	if op == 0x43 {
		if b := r.bytes(4); b != nil {
			return F32, uint64(binary.LittleEndian.Uint32(b))
		}
	} else if b := r.bytes(8); b != nil {
		return F64, binary.LittleEndian.Uint64(b)
	}
	return 0, 0
}

func (r *reader) constExpr() (c Const) {
	c.Op = r.byte()
	switch c.Op {
	case 0x41:
		c.Value = uint64(uint32(r.s64()))
	case 0x42:
		c.Value = uint64(r.s64())
	case 0x43, 0x44:
		_, c.Value = r.floatConst(c.Op)
	case 0x23, 0xd2:
		c.Value = uint64(r.u32())
	case 0xd0:
		r.byte()
	default:
		r.fail("constant expression")
	}
	if r.byte() != 0x0b {
		r.fail("constant expression of more than one instruction")
	}
	return
}

// Decode reads a module.
func Decode(b []byte) (*Module, error) {
	if len(b) < 8 || string(b[:8]) != "\x00asm\x01\x00\x00\x00" {
		return nil, errors.New("kernel: not a module of version 1")
	}
	m := &Module{Exports: map[string]Export{}, Customs: map[string][]byte{}, Start: -1}
	r := &reader{b: b, p: 8}
	var defined []uint32
	for r.p < len(b) && r.err == nil {
		id := r.byte()
		size := int(r.u32())
		end := r.p + size
		if size < 0 || end > len(b) {
			r.fail("section past the end")
			break
		}
		switch id {
		case 0:
			name := r.name()
			if r.err == nil && r.p <= end {
				m.Customs[name] = b[r.p:end]
			}
		case 1:
			for range r.u32() {
				if r.byte() != 0x60 {
					r.fail("type that is no function")
				}
				var t FuncType
				for range r.u32() {
					t.Params = append(t.Params, r.valType())
				}
				for range r.u32() {
					t.Results = append(t.Results, r.valType())
				}
				m.Types = append(m.Types, t)
			}
		case 2:
			for range r.u32() {
				im := Import{Module: r.name(), Name: r.name(), Kind: r.byte()}
				switch im.Kind {
				case KindFunc:
					im.Type = r.u32()
					m.Funcs = append(m.Funcs, im.Type)
					m.ImportedFuncs++
				case KindTable:
					if r.valType() != FuncRef {
						r.fail("table of other than functions")
					}
					im.Limits = r.limits(false)
					m.Tables = append(m.Tables, im.Limits)
				case KindMemory:
					im.Limits = r.limits(true)
					m.Mems = append(m.Mems, im.Limits)
				case KindGlobal:
					im.Global = Global{Type: r.globalType(), Mutable: r.byte() != 0}
					m.Globals = append(m.Globals, im.Global)
					m.ImportedGlobals++
				default:
					r.fail("unknown kind of import")
				}
				m.Imports = append(m.Imports, im)
			}
		case 3:
			for range r.u32() {
				defined = append(defined, r.u32())
			}
		case 4:
			for range r.u32() {
				if r.valType() != FuncRef {
					r.fail("table of other than functions")
				}
				m.Tables = append(m.Tables, r.limits(false))
			}
		case 5:
			for range r.u32() {
				m.Mems = append(m.Mems, r.limits(true))
			}
		case 6:
			for range r.u32() {
				g := Global{Type: r.globalType(), Mutable: r.byte() != 0}
				g.Init = r.constExpr()
				m.Globals = append(m.Globals, g)
			}
		case 7:
			for range r.u32() {
				name := r.name()
				m.Exports[name] = Export{Kind: r.byte(), Index: r.u32()}
			}
		case 8:
			m.Start = int(r.u32())
		case 9:
			for range r.u32() {
				var e Elem
				flags := r.u32()
				switch flags {
				case 0:
					e.Offset = r.constExpr()
				case 1:
					e.Passive = true
					if r.byte() != 0 {
						r.fail("elements that are no functions")
					}
				default:
					r.fail("unsupported kind of element segment")
				}
				for range r.u32() {
					e.Funcs = append(e.Funcs, r.u32())
				}
				m.Elems = append(m.Elems, e)
			}
		case 10:
			for range r.u32() {
				size := int(r.u32())
				body := &reader{b: b[:min(r.p+size, len(b))], p: r.p}
				r.bytes(size)
				var c Code
				for range body.u32() {
					n, t := body.u32(), body.valType()
					if n > 1<<16 {
						body.fail("too many locals")
						break
					}
					for range n {
						c.Locals = append(c.Locals, t)
					}
				}
				if body.err != nil {
					r.err = body.err
				}
				c.Body = body.b[body.p:]
				m.Codes = append(m.Codes, c)
			}
		case 11:
			for range r.u32() {
				var d Data
				switch r.u32() {
				case 0:
					d.Offset = r.constExpr()
				case 1:
					d.Passive = true
				default:
					r.fail("data for another memory")
				}
				d.Bytes = r.bytes(int(r.u32()))
				m.Datas = append(m.Datas, d)
			}
		case 12:
			r.u32()
		default:
			r.fail("unknown section")
		}
		if r.err == nil && r.p > end {
			r.fail("section longer than it says")
		}
		r.p = end
	}
	if r.err != nil {
		return nil, r.err
	}
	m.Funcs = append(m.Funcs, defined...)
	if len(defined) != len(m.Codes) {
		return nil, errors.New("kernel: functions without a body")
	}
	for _, t := range m.Funcs {
		if int(t) >= len(m.Types) {
			return nil, errors.New("kernel: function of an unknown type")
		}
	}
	counts := [...]int{KindFunc: len(m.Funcs), KindTable: len(m.Tables), KindMemory: len(m.Mems), KindGlobal: len(m.Globals)}
	for name, e := range m.Exports {
		if int(e.Kind) >= len(counts) || uint64(e.Index) >= uint64(counts[e.Kind]) {
			return nil, fmt.Errorf("kernel: invalid export %q", name)
		}
	}
	if m.Start >= 0 {
		if m.Start >= len(m.Funcs) {
			return nil, errors.New("kernel: unknown start function")
		}
		t := m.Types[m.Funcs[m.Start]]
		if len(t.Params) != 0 || len(t.Results) != 0 {
			return nil, errors.New("kernel: start function must have no parameters or results")
		}
	}
	return m, nil
}

//go:build arm64 || amd64

package kernel

import (
	"crypto/sha256"
	"encoding/binary"
	"runtime"
	"slices"
	"sync"
)

// A Cache keeps the code that Instantiate compiles, for later instances of
// the same module, in this process or in others (internal/cache). Load
// returns what Store kept under key, or nil. Store may keep data after it
// returns: its parts, one after the other, which do not change.
type Cache interface {
	Load(key []byte) []byte
	Store(key []byte, data ...[]byte)
}

// codeFormat is the version of the data that Store is given, which is part
// of the key. The cache also keeps each build of the program apart from
// the others (internal/cache), so code is never another compiler's.
const codeFormat = 1

// moduleCode is the code of a module, apart from any instance: its bytes,
// and where in them, in units of the machine's instructions, each function
// begins (an imported one at its stub), and the stubs that enter the code,
// start a task and continue after a memory fault.
//
// The code is whatever the compiler made in a slice of its own, before it
// was copied to where it runs: it does not depend on where that is. Every
// branch and call within it is relative, a table of br_table targets holds
// distances from the table, and what it reaches outside itself it finds in
// the instance's context, whose address is in a register. So a copy of the
// bytes runs wherever it is put.
type moduleCode struct {
	code                []byte
	unit                int
	starts              []int
	resume, task, fault int
}

// compile returns the code of module m, from the cache if it has it there.
func compile(m *Module, size uint64, alone bool, hooks map[int]Hook, cache Cache) (*moduleCode, error) {
	var key []byte
	if cache != nil {
		key = codeKey(m, size, alone, hooks)
	}
	if key != nil {
		if cc := decodeCode(cache.Load(key), m); cc != nil {
			return cc, nil
		}
	}
	c := newCompiler(m, size, alone)
	c.hooks = hooks
	st, err := c.module()
	if err != nil {
		return nil, err
	}
	code, unit := c.bytes()
	cc := &moduleCode{code: code, unit: unit, starts: c.starts, resume: st.resume, task: st.task, fault: st.fault}
	if key != nil {
		cache.Store(key, cc.header(), cc.code)
	}
	return cc, nil
}

// codeKey is what the code of a module depends on besides the compiler: the
// module's bytes, how it addresses its memory, whether its atomic accesses
// are plain ones, the hooks, and what the compiler uses of the host's
// processor. It is nil for a module that Decode did not make.
func codeKey(m *Module, size uint64, alone bool, hooks map[int]Hook) []byte {
	sum, ok := m.sum()
	if !ok {
		return nil
	}
	mode := modeOf(m, size)
	flag := func(b bool) uint64 {
		if b {
			return 1
		}
		return 0
	}
	key := binary.AppendUvarint(nil, codeFormat)
	key = append(key, runtime.GOARCH...)
	key = append(key, 0)
	key = append(key, machineKey()...)
	key = append(key, 0)
	key = append(key, sum[:]...)
	for _, v := range []uint64{flag(mode.mem64), flag(mode.wide), uint64(mode.maskBits), flag(mode.table64), flag(alone)} {
		key = binary.AppendUvarint(key, v)
	}
	fns := make([]int, 0, len(hooks))
	for fn := range hooks {
		fns = append(fns, fn)
	}
	slices.Sort(fns)
	for _, fn := range fns {
		h := hooks[fn]
		for _, v := range []uint64{uint64(fn), uint64(h.ID), flag(h.CanReturn), uint64(h.Arg), h.AtLeast} {
			key = binary.AppendUvarint(key, v)
		}
	}
	return key
}

// header is what precedes the code in the cache: the unit, how many
// functions there are, the stubs, and where each function begins, all as
// 32-bit numbers.
func (cc *moduleCode) header() []byte {
	h := make([]byte, 0, 4*(5+len(cc.starts)))
	for _, v := range []int{cc.unit, len(cc.starts), cc.resume, cc.task, cc.fault} {
		h = binary.LittleEndian.AppendUint32(h, uint32(v))
	}
	for _, s := range cc.starts {
		h = binary.LittleEndian.AppendUint32(h, uint32(s))
	}
	return h
}

// decodeCode is the code of the cache's data b for module m, or nil if
// b is not code for this machine and for as many functions as m has, that
// begin and end within it.
func decodeCode(b []byte, m *Module) *moduleCode {
	word := func(i int) int { return int(binary.LittleEndian.Uint32(b[4*i:])) }
	if len(b) < 4*5 {
		return nil
	}
	cc := &moduleCode{unit: word(0), resume: word(2), task: word(3), fault: word(4)}
	n := word(1)
	_, unit := (&machine{}).bytes()
	if cc.unit != unit || n != len(m.Funcs) || len(b) < 4*(5+n) {
		return nil
	}
	cc.code = b[4*(5+n):]
	end := len(cc.code) / unit
	if len(cc.code)%unit != 0 || cc.resume >= end || cc.task >= end || cc.fault >= end {
		return nil
	}
	cc.starts = make([]int, n)
	for i := range cc.starts {
		s := word(5 + i)
		if s >= end || i > m.ImportedFuncs && s < cc.starts[i-1] {
			return nil
		}
		cc.starts[i] = s
	}
	return cc
}

// sumPiece is how many bytes of a module one goroutine hashes for Sum.
const sumPiece = 1 << 20

// Sum is the hash of a module's bytes that the cache keeps its code by:
// SHA-256 of their length and of the SHA-256 of each piece of sumPiece
// bytes, which the host's processors hash at once.
func Sum(b []byte) [sha256.Size]byte {
	pieces := make([][sha256.Size]byte, (len(b)+sumPiece-1)/sumPiece)
	var wg sync.WaitGroup
	for i := range pieces {
		wg.Go(func() {
			pieces[i] = sha256.Sum256(b[i*sumPiece : min(len(b), (i+1)*sumPiece)])
		})
	}
	wg.Wait()
	h := sha256.New()
	h.Write(binary.LittleEndian.AppendUint64(nil, uint64(len(b))))
	for _, p := range pieces {
		h.Write(p[:])
	}
	return [sha256.Size]byte(h.Sum(nil))
}

// KnowSum gives the module the Sum of the bytes it was decoded from, which
// the program had at hand (a bundle's, computed when it was built), so that
// it is not computed again. It does nothing once the module has its sum.
func (m *Module) KnowSum(sum [sha256.Size]byte) {
	m.sumOnce.Do(func() {
		m.hash, m.hashed = sum, m.raw != nil
	})
}

// sum is the module's Sum, which a module that Decode did not make has
// none of.
func (m *Module) sum() ([sha256.Size]byte, bool) {
	m.sumOnce.Do(func() {
		if m.raw != nil {
			m.hash, m.hashed = Sum(m.raw), true
		}
	})
	return m.hash, m.hashed
}

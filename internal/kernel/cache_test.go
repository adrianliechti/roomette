//go:build arm64 || amd64

package kernel

import (
	"bytes"
	"slices"
	"testing"
	"unsafe"
)

// A memCache keeps code in memory, and counts what it is asked.
type memCache struct {
	entries             map[string][]byte
	loads, hits, stores int
}

func (c *memCache) Load(key []byte) []byte {
	c.loads++
	b, ok := c.entries[string(key)]
	if ok {
		c.hits++
	}
	return b
}

func (c *memCache) Store(key []byte, data ...[]byte) {
	if c.entries == nil {
		c.entries = map[string][]byte{}
	}
	c.stores++
	c.entries[string(key)] = bytes.Join(data, nil)
}

// cachedInstance instantiates mod twice, through a cache: the first
// instance compiles the code and keeps it in the cache, and the second,
// while the first still has its code, takes the code from the cache and
// runs it at another address.
func cachedInstance(t testing.TB, mod *Module, o Options) *Instance {
	t.Helper()
	c := &memCache{}
	o.Cache = c
	first, err := Instantiate(mod, o)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	inst, err := Instantiate(mod, o)
	if err != nil {
		t.Fatal(err)
	}
	if c.stores != 1 || c.hits != 1 {
		t.Fatalf("%d stores and %d hits", c.stores, c.hits)
	}
	if &inst.code[0] == &first.code[0] || !bytes.Equal(inst.code[:len(first.code)], first.code) {
		t.Fatal("the cached code is not the same bytes at another address")
	}
	return inst
}

// The bundled kernel's code from the cache is what the compiler made, and
// it is found only for the same module, memory, kind of atomic accesses and
// hooks.
func TestKernelCodeCache(t *testing.T) {
	m := kernel(t)
	c := &memCache{}
	made, err := compile(m, 3<<30, false, nil, c)
	if err != nil {
		t.Fatal(err)
	}
	if c.stores != 1 || c.hits != 0 {
		t.Fatalf("%d stores and %d hits", c.stores, c.hits)
	}
	taken, err := compile(m, 1<<30, false, nil, c)
	if err != nil {
		t.Fatal(err)
	}
	if c.hits != 1 || c.stores != 1 {
		t.Fatalf("a memory of up to 4 GiB: %d stores and %d hits", c.stores, c.hits)
	}
	if !bytes.Equal(taken.code, made.code) || unsafe.SliceData(taken.code) == unsafe.SliceData(made.code) ||
		taken.unit != made.unit || taken.resume != made.resume || taken.task != made.task || taken.fault != made.fault ||
		!slices.Equal(taken.starts, made.starts) {
		t.Fatal("the cache gave back other code")
	}

	key := codeKey(m, 3<<30, false, nil)
	other, err := Decode(append(bytes.Clone(m.raw), 0, 2, 1, 'x'))
	if err != nil {
		t.Fatal(err)
	}
	for name, k := range map[string][]byte{
		"plain atomic accesses": codeKey(m, 3<<30, true, nil),
		"more than 4 GiB":       codeKey(m, 6<<30, false, nil),
		"more than 8 GiB":       codeKey(m, 9<<30, false, nil),
		"a hook":                codeKey(m, 3<<30, false, map[int]Hook{m.ImportedFuncs: {}}),
		"a hook that answers":   codeKey(m, 3<<30, false, map[int]Hook{m.ImportedFuncs: {CanReturn: true}}),
		"another module":        codeKey(other, 3<<30, false, nil),
	} {
		if bytes.Equal(k, key) {
			t.Errorf("%s: the same key", name)
		}
	}
	if !bytes.Equal(codeKey(m, 6<<30, false, nil), codeKey(m, 7<<30, false, nil)) {
		t.Error("6 and 7 GiB of memory: other keys for the same code")
	}
	if codeKey(&Module{}, 3<<30, false, nil) != nil {
		t.Error("a key for a module that Decode did not make")
	}
}

// A module's sum is Sum of its bytes, unless the program knew it before.
func TestKnowSum(t *testing.T) {
	raw := tmod{funcs: []tfunc{{name: "a"}}}.bytes()
	m, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if sum, ok := m.sum(); !ok || sum != Sum(raw) {
		t.Fatal("the sum of a decoded module is not Sum of its bytes")
	}
	m.KnowSum([32]byte{1})
	if sum, _ := m.sum(); sum != Sum(raw) {
		t.Error("KnowSum changed a sum that the module had")
	}
	known, _ := Decode(raw)
	known.KnowSum([32]byte{1})
	if sum, ok := known.sum(); !ok || sum != [32]byte{1} {
		t.Error("KnowSum: the module does not have the sum")
	}
	if !bytes.Equal(codeKey(m, pageSize, false, nil), codeKey(m, pageSize, false, nil)) || bytes.Equal(codeKey(m, pageSize, false, nil), codeKey(known, pageSize, false, nil)) {
		t.Error("the code's key is not of the sum")
	}
	none := &Module{}
	none.KnowSum([32]byte{1})
	if _, ok := none.sum(); ok {
		t.Error("a module that Decode did not make has a sum")
	}
}

// Data that is not code for the module is no code.
func TestKernelCodeCacheData(t *testing.T) {
	m, err := Decode(tmod{funcs: []tfunc{{name: "a"}, {name: "b"}}}.bytes())
	if err != nil {
		t.Fatal(err)
	}
	cc, err := compile(m, pageSize, false, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	good := append(cc.header(), cc.code...)
	if decodeCode(good, m) == nil {
		t.Fatal("the code's own data is no code")
	}
	end := uint32(len(cc.code) / cc.unit)
	patch := func(word int, v uint32) []byte {
		b := bytes.Clone(good)
		b[4*word], b[4*word+1], b[4*word+2], b[4*word+3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24)
		return b
	}
	for name, b := range map[string][]byte{
		"nothing":                 nil,
		"a short header":          good[:12],
		"another unit":            patch(0, uint32(cc.unit+1)),
		"another number of funcs": patch(1, 3),
		"a stub past the end":     patch(2, end),
		"a function past the end": patch(5, end),
		"functions out of order":  patch(6, 0),
		"no room for the starts":  good[:4*6],
	} {
		if decodeCode(b, m) != nil {
			t.Errorf("%s: code", name)
		}
	}
}

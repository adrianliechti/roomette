//go:build arm64 || amd64

package kernel

import (
	"math/rand/v2"
	"os"
	"testing"
)

// readFirst says which locals of a function some path reads before it
// writes them, and so has to find zero: what pin has to find at least. It
// follows the paths themselves, where pin only looks at which block a
// write is in. Where paths meet, at the end of a block, a local counts as
// written if every path that comes there wrote it. A loop begins with what
// was written before it: what its branches back wrote is more.
func readFirst(t *testing.T, nparams, n int, body []byte) []bool {
	type block struct {
		op      byte   // 0x02, 0x03, 0x04, or 0x05 for an if in its else
		before  []bool // what was written where it begins
		dead    bool   // and whether that is reached
		after   []bool // what every path to its end wrote
		reached bool   // whether any comes there
	}
	c := &compiler{body: body}
	need, cur, dead := make([]bool, n), make([]bool, n), false
	for i := range nparams {
		cur[i] = true
	}
	var open []*block
	meet := func(b *block) {
		switch {
		case dead:
		case !b.reached:
			b.after, b.reached = append([]bool(nil), cur...), true
		default:
			for i := range cur {
				b.after[i] = b.after[i] && cur[i]
			}
		}
	}
	branch := func(depth uint32) {
		if int(depth) >= len(open) {
			return // the function's own block: a return
		}
		if b := open[len(open)-1-int(depth)]; b.op != 0x03 {
			meet(b)
		}
	}
	for c.pc < len(c.body) {
		op := c.body[c.pc]
		c.pc++
		save := c.pc
		switch op {
		case 0x02, 0x03, 0x04:
			open = append(open, &block{op: op, before: append([]bool(nil), cur...), dead: dead})
		case 0x05:
			b := open[len(open)-1]
			meet(b)
			b.op, cur, dead = 0x05, append([]bool(nil), b.before...), b.dead
		case 0x0b:
			if len(open) == 0 {
				break
			}
			b := open[len(open)-1]
			open = open[:len(open)-1]
			meet(b)
			if b.op == 0x04 { // no else: the condition may have been false
				cur, dead = b.before, b.dead
				meet(b)
			}
			if dead = !b.reached; !dead {
				cur = b.after
			}
		case 0x00, 0x0f:
			dead = true
		case 0x0c:
			branch(c.u32())
			dead = true
		case 0x0d:
			branch(c.u32())
		case 0x0e:
			for range c.u32() + 1 {
				branch(c.u32())
			}
			dead = true
		case 0x20:
			if i := c.u32(); int(i) < n && !cur[i] && !dead {
				need[i] = true
			}
		case 0x21, 0x22:
			if i := c.u32(); int(i) < n {
				cur[i] = true
			}
		}
		c.pc = save
		c.skip(op)
	}
	if c.err != nil {
		t.Fatal(c.err)
	}
	return need
}

// pinned is which locals pin has start as zero.
func pinned(t *testing.T, params []ValType, code *Code) []bool {
	c := &compiler{ft: &FuncType{Params: params}}
	c.pin(code)
	if c.err != nil {
		t.Fatal(c.err)
	}
	zero := make([]bool, len(c.homes))
	for i, h := range c.homes {
		zero[i] = h.zero
	}
	return zero
}

// TestLocalsReadFirst checks that pin has every local start as zero that a
// path reads before it writes it: in random bodies of blocks, loops, ifs
// and branches, and in every function of the bundled kernel.
func TestLocalsReadFirst(t *testing.T) {
	check := func(what string, params []ValType, code *Code) (zeroed, needed int) {
		n := len(params) + len(code.Locals)
		need, zero := readFirst(t, len(params), n, code.Body), pinned(t, params, code)
		for i := len(params); i < n; i++ {
			if need[i] && !zero[i] {
				t.Fatalf("%s: local %d may be read before it is written, and does not start as zero\n% x", what, i, code.Body)
			}
			if zero[i] {
				zeroed++
			}
			if need[i] {
				needed++
			}
		}
		return
	}

	rng := rand.New(rand.NewPCG(1, 2))
	const locals = 6
	var gen func(depth, size int) []byte
	gen = func(depth, size int) (b []byte) {
		for range rng.IntN(size + 1) {
			local, label := uint64(rng.IntN(locals+1)), uint64(rng.IntN(depth+1))
			switch k := rng.IntN(22); {
			case k < 6:
				b = cat(b, get(local))
			case k < 10:
				b = cat(b, set(local))
			case k < 12:
				b = cat(b, tee(local))
			case k < 13:
				b = cat(b, br(label))
			case k < 15:
				b = cat(b, brIf(label))
			case k < 16:
				b = cat(b, []byte{0x0e, 2}, leb(label), leb(uint64(rng.IntN(depth+1))), leb(uint64(rng.IntN(depth+1))))
			case k < 17:
				b = append(b, []byte{0x0f, 0x00}[rng.IntN(2)])
			case depth >= 5:
			case k < 19:
				b = cat(b, block(void), gen(depth+1, size), end)
			case k < 20:
				b = cat(b, loop(void), gen(depth+1, size), end)
			case k < 21:
				b = cat(b, if_(void), gen(depth+1, size), end)
			default:
				b = cat(b, if_(void), gen(depth+1, size), else_, gen(depth+1, size), end)
			}
		}
		return b
	}
	types := make([]ValType, locals)
	for i := range types {
		types[i] = I64
	}
	zeroed, needed := 0, 0
	for range 200000 {
		z, n := check("a random body", []ValType{I64}, &Code{Locals: types, Body: cat(gen(0, 6), end)})
		zeroed, needed = zeroed+z, needed+n
	}
	t.Logf("random bodies: %d locals start as zero, %d are read first", zeroed, needed)

	b, err := os.ReadFile("../../bundle/roomette.wasm")
	if err != nil {
		t.Fatal(err)
	}
	m, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	all, zeroed, needed := 0, 0, 0
	for i := range m.Codes {
		code := &m.Codes[i]
		z, n := check("the kernel", m.Types[m.Funcs[m.ImportedFuncs+i]].Params, code)
		all, zeroed, needed = all+len(code.Locals), zeroed+z, needed+n
	}
	t.Logf("the kernel: %d of %d locals start as zero, %d are read first", zeroed, all, needed)
	if zeroed == 0 || zeroed > all/2 {
		t.Errorf("%d of the kernel's %d locals start as zero", zeroed, all)
	}
}

// TestLocalsStartAsZero runs functions that read locals before they write
// them, on some paths or on all, over a stack and registers that the
// functions before them left full: each has to find zero.
func TestLocalsStartAsZero(t *testing.T) {
	const (
		eqz64, eqz32, add, sub, drop = 0x50, 0x45, 0x7c, 0x7d, 0x1a
		p, l, a                      = 0, 1, 2 // the parameter and two locals
	)
	i64 := []ValType{I64}
	shapes := []struct {
		name string
		body []byte
		want func(p uint64) uint64
	}{
		{"first", get(l), func(uint64) uint64 { return 0 }},
		{"top", cat(i64c(9), set(l), get(l)), func(uint64) uint64 { return 9 }},
		// Written in an if that may not run.
		{"arm", cat(get(p), []byte{eqz64}, if_(void), i64c(5), set(l), end, get(l)),
			func(p uint64) uint64 { return 5 * b2u(p == 0) }},
		// Written in one arm, read in the other.
		{"else", cat(get(p), []byte{eqz64}, if_(byte(I64)), i64c(5), set(l), get(l), else_, get(l), end),
			func(p uint64) uint64 { return 5 * b2u(p == 0) }},
		// Written in a block that a branch may leave first.
		{"left", cat(block(void), get(p), []byte{eqz64}, brIf(0), i64c(7), set(l), end, get(l)),
			func(p uint64) uint64 { return 7 * b2u(p != 0) }},
		// Read in a loop before the loop writes it, and summed in another.
		{"loop", cat(loop(void), get(a), get(l), []byte{add}, set(a), i64c(3), set(l),
			get(p), i64c(1), []byte{sub}, tee(p), []byte{eqz64, eqz32}, brIf(0), end, get(a)),
			func(p uint64) uint64 { return 3 * (p - 1) }},
		// Written in a block and read after it.
		{"after", cat(block(void), i64c(4), set(l), block(void), get(p), []byte{eqz64}, brIf(1),
			get(l), i64c(1), []byte{add}, set(l), end, end, get(l)),
			func(p uint64) uint64 { return 4 + b2u(p != 0) }},
		// Written in a branch table's cases, but not in all.
		{"table", cat(block(void), block(void), block(void), get(p), []byte{0xa7, 0x0e, 2, 0, 1, 2}, end,
			i64c(11), set(l), br(1), end, i64c(22), set(l), end, get(l)),
			func(p uint64) uint64 { return []uint64{11, 22, 0}[min(p, 2)] }},
	}
	// Each shape twice: as it is, with locals of the stack, and with more
	// reads at its end, which give the locals registers.
	var funcs []tfunc
	const dirty = 0
	var fill []byte
	filled := make([]ValType, 48)
	for i := range filled {
		filled[i] = I64
		fill = cat(fill, i64c(0x5a5a5a5a5a5a5a5a+int64(i)), set(uint64(i)))
	}
	funcs = append(funcs, tfunc{name: "dirty", locals: filled, body: fill})
	for _, s := range shapes {
		more := cat(get(l), []byte{drop}, get(l), []byte{drop}, get(a), []byte{drop}, get(a), []byte{drop}, get(a), []byte{drop})
		for k, body := range [][]byte{s.body, cat(s.body, more)} {
			shape := uint64(len(funcs))
			funcs = append(funcs, tfunc{params: i64, results: i64, locals: []ValType{I64, I64}, body: body})
			// The caller fills its registers and the stack below it.
			var caller []byte
			held := make([]ValType, 8)
			for i := range held {
				held[i] = I64
				j := uint64(1 + i)
				caller = cat(caller, i64c(-0x1234567-int64(i)), set(j), get(j), []byte{drop}, get(j), []byte{drop})
			}
			caller = cat(caller, call(dirty), get(p), call(shape))
			for i := range held {
				caller = cat(caller, get(uint64(1+i)), []byte{drop})
			}
			funcs = append(funcs, tfunc{name: s.name + []string{"", "-registers"}[k], params: i64, results: i64, locals: held, body: caller})
		}
	}
	defer func(before bool) { zeroLocals = before }(zeroLocals)
	for _, all := range []bool{false, true} {
		zeroLocals = all
		inst := instance(t, tmod{funcs: funcs}, nil, nil)
		for _, s := range shapes {
			for _, name := range []string{s.name, s.name + "-registers"} {
				for _, p := range []uint64{0, 1, 2, 5} {
					if s.name == "loop" && p == 0 {
						continue
					}
					if got, want := run(t, inst, name, p), s.want(p); got != want {
						t.Errorf("%s(%d) = %#x, want %#x (every local zeroed: %v)", name, p, got, want, all)
					}
				}
			}
		}
	}
}

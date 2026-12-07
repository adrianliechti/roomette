package kernel

import "sync"

// names are the module's functions by their index, as its name section
// has them: "" for one that it does not name.
type names struct {
	once sync.Once
	of   []string
}

// FuncName is the name of function fn, from the module's name section, or
// "" if it has none.
func (m *Module) FuncName(fn int) string {
	m.names.once.Do(m.readNames)
	if fn < 0 || fn >= len(m.names.of) {
		return ""
	}
	return m.names.of[fn]
}

// readNames reads the function names of the name section: its subsection
// 1, a vector of indexes and names. A section that does not read so names
// nothing.
func (m *Module) readNames() {
	r := &reader{b: m.Customs["name"]}
	for r.p < len(r.b) && r.err == nil {
		id, size := r.byte(), int(r.u32())
		if r.err != nil || size > len(r.b)-r.p {
			return
		}
		end := r.p + size
		if id != 1 {
			r.p = end
			continue
		}
		of := make([]string, len(m.Funcs))
		for n := r.u32(); n > 0 && r.err == nil; n-- {
			fn, name := r.u32(), r.name()
			if r.err == nil && int(fn) < len(of) {
				of[fn] = name
			}
		}
		if r.err == nil {
			m.names.of = of
		}
		return
	}
}

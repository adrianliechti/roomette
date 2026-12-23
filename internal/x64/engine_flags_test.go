//go:build amd64 || arm64

package x64

import "testing"

// exactFlags sets ExactFlags for the code that a test translates from here on.
func exactFlags(t *testing.T, exact bool) {
	was := ExactFlags
	ExactFlags = exact
	t.Cleanup(func() { ExactFlags = was })
}

// With ExactFlags a fault leaves the flags that the guest had before the
// instruction, also where translated code finds them dead and changes the
// host's: a look at the table, the charge of the budget, the checks before a
// division (translator.valid). Each program runs on the interpreter and
// translated, and both have to stop the same way. Without, all but the
// flags is the same.
func TestEngineFaultFlags(t *testing.T) {
	t.Run("exact", func(t *testing.T) { testFaultFlags(t, true) })
	t.Run("fast", func(t *testing.T) { testFaultFlags(t, false) })
}

func testFaultFlags(t *testing.T, exact bool) {
	exactFlags(t, exact)
	const flags = 0x202 | CF | PF | AF | ZF | SF | OF
	hlt := []byte{0xf4}
	for _, tc := range []struct {
		name string
		code []byte
		rdi  uint64 // 0x5000 is not mapped
		rsp  uint64
	}{
		// add rax,[rdi]; xor ecx,ecx
		{"add of a missing page", []byte{0x48, 0x03, 0x07, 0x31, 0xc9}, 0x5000, 0x2800},
		{"add", []byte{0x48, 0x03, 0x07, 0x31, 0xc9}, 0x2010, 0x2800},
		// mov rax,[rsi]; inc ecx; mov rbx,[rdi]; add eax,ebx: the flags
		// of INC but its carry, which is from before.
		{"inc between loads", []byte{0x48, 0x8b, 0x06, 0xff, 0xc1, 0x48, 0x8b, 0x1f, 0x01, 0xd8}, 0x5000, 0x2800},
		{"inc between loads that work", []byte{0x48, 0x8b, 0x06, 0xff, 0xc1, 0x48, 0x8b, 0x1f, 0x01, 0xd8}, 0x2010, 0x2800},
		// mov rax,[rsi]; shl dword [rsi],cl with CL zero, which sets no
		// flag; mov rbx,[rdi]; add eax,ebx
		{"shift by zero", []byte{0x48, 0x8b, 0x06, 0xd3, 0x26, 0x48, 0x8b, 0x1f, 0x01, 0xd8}, 0x5000, 0x2800},
		// mov rax,[rsi]; div rcx with RCX zero
		{"division by zero", []byte{0x48, 0x8b, 0x06, 0x48, 0xf7, 0xf1}, 0x2010, 0x2800},
		// mov rax,[rsi]; push rax; push rbx; xor ecx,ecx: the pushes
		// to a page that is not there
		{"pushes to a missing page", []byte{0x48, 0x8b, 0x06, 0x50, 0x53, 0x31, 0xc9}, 0x2010, 0x5010},
	} {
		type result struct {
			ev, rip, flags, addr uint64
			gpr                  [16]uint64
		}
		var got [2]result
		for k, native := range []bool{false, true} {
			c, m, r := bareCPU()
			if native {
				c.EnableNative()
				if c.eng == nil || !c.eng.ready() {
					c.Close()
					t.Skip("executable memory unavailable")
				}
			}
			copy(m.page[0][0x100:], append(append([]byte{}, tc.code...), hlt...))
			le.PutUint64(m.page[2][0:], 0x1234)
			le.PutUint64(m.page[2][0x10:], 0x5678)
			r.rip, r.flags = 0x100, flags
			r.gpr[0], r.gpr[1], r.gpr[2], r.gpr[3] = 1, 0, 0, 5
			r.gpr[4], r.gpr[6], r.gpr[7] = tc.rsp, 0x2000, tc.rdi
			ev := run(c, 128)
			got[k] = result{ev, r.rip, r.flags, c.addr, r.gpr}
			if !exact && ev != gpf { // HLT's comes after flags that are not dead
				got[k].flags &^= ArithmeticFlags
			}
			if native && c.NativeInstructions == 0 && tc.code[0] == 0x48 && tc.code[1] == 0x8b {
				t.Errorf("%s: nothing translated", tc.name)
			}
			c.Close()
		}
		if got[0] != got[1] {
			t.Errorf("%s:\ninterpreted %+v\ntranslated  %+v", tc.name, got[0], got[1])
		}
	}
}

func TestCheckFlags(t *testing.T) {
	for flags, ok := range map[string]bool{"": true, "fast": true, "exact": true, "1": false} {
		t.Setenv("ROOMETTE_X64_FLAGS", flags)
		if err := CheckFlags(); (err == nil) != ok {
			t.Errorf("ROOMETTE_X64_FLAGS=%s: %v", flags, err)
		}
	}
}

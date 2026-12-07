//go:build amd64 || arm64

package x64

import (
	"bytes"
	"debug/elf"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestSIMDWorkloads runs the programs of examples/bench/simd on the engine
// without a kernel: each as a static Linux process of its own, with the
// system calls that glibc's start, its stdio and its exit make answered
// here. It reports, for each workload, the time that a program built for
// x86-64-v3 takes in a guest offered v3 and in one offered v4, and that
// the program built for v4 takes in a guest offered v4, as ratios to the
// first, with the instructions that ran, how many of them translated code
// ran, and the instructions that it handed to the interpreter most often.
//
// ROOMETTE_SIMD is the directory with simd-amd64-v3 and simd-amd64-v4
// (examples/bench/simd/build.sh), ROOMETTE_SIMD_WORKLOADS the workloads,
// all by default, and ROOMETTE_SIMD_RUNS how many times each runs, of
// which the fastest counts.
func TestSIMDWorkloads(t *testing.T) {
	dir := os.Getenv("ROOMETTE_SIMD")
	if dir == "" {
		t.Skip("ROOMETTE_SIMD names the directory of the simd programs")
	}
	workloads := []string{"dot", "saxpy", "isum", "histogram", "matmul", "memcpy", "strlen", "memchr"}
	if w := os.Getenv("ROOMETTE_SIMD_WORKLOADS"); w != "" {
		workloads = strings.Split(w, ",")
	}
	runs := 1
	fmt.Sscan(os.Getenv("ROOMETTE_SIMD_RUNS"), &runs)
	configs := []struct {
		name, program string
		isa           uint64
	}{
		{"v3 program, v3 guest", "simd-amd64-v3", baseISA | V3ISA},
		{"v3 program, v4 guest", "simd-amd64-v3", baseISA | V3ISA | V4ISA},
		{"v4 program, v4 guest", "simd-amd64-v4", baseISA | V3ISA | V4ISA},
	}
	var table strings.Builder
	fmt.Fprintf(&table, "\n| Workload | %s | %s | %s |\n| --- | --: | --: | --: |\n", configs[0].name, configs[1].name, configs[2].name)
	for _, w := range workloads {
		var first time.Duration
		var cells []string
		var output string
		for k, cf := range configs {
			image, err := os.ReadFile(filepath.Join(dir, cf.program))
			if err != nil {
				t.Fatal(err)
			}
			var best *simdResult
			for range max(runs, 1) {
				r := runSIMD(t, image, cf.isa, w)
				if best == nil || r.took < best.took {
					best = r
				}
			}
			if k == 0 {
				first, output = best.took, best.out
			} else if best.out != output {
				t.Errorf("%s, %s: printed %q, the v3 program in a v3 guest %q", w, cf.name, best.out, output)
			}
			t.Logf("%s, %s: %v, %d instructions, %d translated (%.3f%% interpreted), %d returns to the interpreter; %q",
				w, cf.name, best.took.Round(time.Millisecond), best.insts, best.native,
				100*float64(best.insts-best.native)/float64(max(best.insts, 1)), best.returns, best.out)
			for _, s := range best.steps {
				t.Logf("    %8d  %s", s.n, s.name)
			}
			cells = append(cells, fmt.Sprintf("%.2f (%v)", float64(best.took)/float64(first), best.took.Round(time.Millisecond)))
		}
		fmt.Fprintf(&table, "| `%s` | %s |\n", w, strings.Join(cells, " | "))
	}
	t.Log(table.String())
}

type simdResult struct {
	took                   time.Duration
	insts, native, returns uint64
	out                    string
	steps                  []simdStep
}

type simdStep struct {
	name string
	n    uint64
}

// procMemory is the memory of a process: pages, each with what may be
// done with it (1 read, 2 write, 4 run code), as UserPage's access asks.
type procMemory struct {
	pages map[uint64]*procPage
}

type procPage struct {
	b    [4096]byte
	prot uint8
}

func (*procMemory) SetAddressSpace(uint64, uint64) {}
func (m *procMemory) UserPage(addr uint64, access uint32) []byte {
	p := m.pages[addr>>12]
	if p == nil || access > 2 || p.prot&(1<<access) == 0 {
		return nil
	}
	return p.b[:]
}

// procMap maps the pages of [from, to) with prot, keeping what those
// already mapped have.
func (m *procMemory) procMap(from, to uint64, prot uint8) {
	for p := from >> 12; p < (to+4095)>>12; p++ {
		if m.pages[p] == nil {
			m.pages[p] = &procPage{}
		}
		m.pages[p].prot = prot
	}
}

func (m *procMemory) write(at uint64, b []byte) {
	for len(b) > 0 {
		p := m.pages[at>>12]
		n := copy(p.b[at&4095:], b)
		b, at = b[n:], at+uint64(n)
	}
}

func (m *procMemory) read(at uint64, n int) []byte {
	var out []byte
	for len(out) < n {
		p := m.pages[at>>12]
		if p == nil {
			return nil
		}
		chunk := p.b[at&4095:]
		chunk = chunk[:min(len(chunk), n-len(out))]
		out = append(out, chunk...)
		at += uint64(len(chunk))
	}
	return out
}

// runSIMD runs a static program with one argument in a guest offered isa.
func runSIMD(t *testing.T, image []byte, isa uint64, arg string) *simdResult {
	t.Helper()
	withISA(t, isa)
	f, err := elf.NewFile(bytes.NewReader(image))
	if err != nil {
		t.Fatal(err)
	}
	m := &procMemory{pages: map[uint64]*procPage{}}
	var end, phdr uint64
	for _, p := range f.Progs {
		switch p.Type {
		case elf.PT_LOAD:
			prot := uint8(0)
			if p.Flags&elf.PF_R != 0 {
				prot |= 1
			}
			if p.Flags&elf.PF_W != 0 {
				prot |= 2
			}
			if p.Flags&elf.PF_X != 0 {
				prot |= 4
			}
			m.procMap(p.Vaddr, p.Vaddr+p.Memsz, prot|1)
			data := make([]byte, p.Filesz)
			if _, err := p.ReadAt(data, 0); err != nil {
				t.Fatal(err)
			}
			m.write(p.Vaddr, data)
			end = max(end, p.Vaddr+p.Memsz)
			if p.Off == 0 {
				phdr = p.Vaddr + 64 // e_phoff of an executable that has it there
			}
		case elf.PT_PHDR:
			phdr = p.Vaddr
		}
	}
	brk := (end + 4095) &^ 4095
	// The stack: the strings, the auxiliary vector, the environment and
	// the arguments.
	const stackTop = 0x7ffffff00000
	m.procMap(stackTop-1<<20, stackTop, 3)
	sp := uint64(stackTop - 256)
	strs := sp
	put := func(s string) uint64 {
		at := strs
		m.write(at, append([]byte(s), 0))
		strs += uint64(len(s) + 1)
		return at
	}
	name, argument, platform := put("/simd"), put(arg), put("x86_64")
	random := strs
	m.write(random, []byte("0123456789abcdef"))
	var words []uint64
	words = append(words, 2, name, argument, 0, 0)
	for _, a := range [][2]uint64{
		{3, phdr}, {4, 56}, {5, uint64(len(f.Progs))}, {6, 4096}, {7, 0}, {8, 0}, {9, f.Entry},
		{11, 0}, {12, 0}, {13, 0}, {14, 0}, {16, 0x178bfbff}, {17, 100}, {15, platform}, {23, 0},
		{25, random}, {26, 2}, {31, name}, {51, 8192}, {0, 0},
	} {
		words = append(words, a[0], a[1])
	}
	sp = (sp - 512 - 8*uint64(len(words))) &^ 15
	for k, v := range words {
		var b [8]byte
		le.PutUint64(b[:], v)
		m.write(sp+8*uint64(k), b[:])
	}

	c := New(make([]byte, 4096), m)
	c.SetISA(^uint64(0))
	r := c.frame(128)
	r.flags, r.fpuCW, r.fpuTW, r.mxcsr = 0x202, 0x37f, 0xffff, 0x1f80
	r.xcr0 = taskXCR0()
	r.rip, r.gpr[4] = f.Entry, sp
	defer c.Close()
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	c.eng.stats.Steps = map[string]uint64{}

	mmapAt := uint64(0x7f0000000000)
	var out bytes.Buffer
	began := time.Now()
	result := &simdResult{}
	for {
		ev := run(c, 1<<40)
		if ev != syscall {
			t.Fatalf("event %d at %#x, address %#x", ev, r.rip, le.Uint64(c.ram[48:]))
		}
		g := &r.gpr
		nr, a0, a1, a2 := g[0], g[7], g[6], g[2]
		ret := uint64(0)
		const enosys, enoent, enotty = 1<<64 - 38, 1<<64 - 2, 1<<64 - 25
		switch nr {
		case 0: // read
			ret = 0
		case 1: // write
			out.Write(m.read(a1, int(a2)))
			ret = a2
		case 3: // close
		case 5, 262: // fstat, newfstatat: a character device
			st := a1
			if nr == 262 {
				st = a2
			}
			var b [144]byte
			le.PutUint32(b[24:], 0o20620)
			m.write(st, b[:])
		case 9: // mmap: anonymous memory
			n := (a1 + 4095) &^ 4095
			at := a0
			if at == 0 || g[10]&0x10 == 0 {
				mmapAt -= n
				at = mmapAt
			}
			m.procMap(at, at+n, 3|uint8(a2&4))
			for p := at; p < at+n; p += 4096 {
				m.pages[p>>12].b = [4096]byte{}
			}
			ret = at
		case 10: // mprotect
			prot := uint8(a2 & 7)
			for p := a0 >> 12; p < (a0+a1+4095)>>12; p++ {
				if pg := m.pages[p]; pg != nil {
					pg.prot = prot
				}
			}
		case 11: // munmap
			for p := a0 >> 12; p < (a0+a1+4095)>>12; p++ {
				delete(m.pages, p)
			}
		case 12: // brk
			if a0 > brk {
				m.procMap(brk, a0, 3)
				brk = a0
			}
			ret = brk
		case 13, 14: // rt_sigaction, rt_sigprocmask
		case 16: // ioctl
			ret = enotty
		case 39, 186, 218: // getpid, gettid, set_tid_address
			ret = 1
		case 60, 231: // exit, exit_group
			result.took = time.Since(began)
			result.out = strings.TrimSpace(out.String())
			result.insts, result.native = c.count, c.NativeInstructions
			st := &c.eng.stats
			result.returns = st.Why[0] + st.Why[2] + st.Why[3]
			for name, n := range st.Steps {
				result.steps = append(result.steps, simdStep{name, n})
			}
			sort.Slice(result.steps, func(i, j int) bool {
				return result.steps[i].n > result.steps[j].n || result.steps[i].n == result.steps[j].n && result.steps[i].name < result.steps[j].name
			})
			result.steps = result.steps[:min(len(result.steps), 12)]
			if a0 != 0 {
				t.Fatalf("exit %d: %s", a0, out.String())
			}
			return result
		case 63: // uname
			var b [390]byte
			for k, s := range []string{"Linux", "roomette", "6.12.0", "#1", "x86_64"} {
				copy(b[65*k:], s)
			}
			m.write(a0, b[:])
		case 158: // arch_prctl
			switch a0 {
			case 0x1002:
				r.fsBase = a1
			case 0x1001:
				r.gsBase = a1
			default:
				ret = enosys
			}
		case 273: // set_robust_list
		case 302: // prlimit64
			if a2 != 0 {
				var b [16]byte
				le.PutUint64(b[:], 8<<20)
				le.PutUint64(b[8:], ^uint64(0))
				m.write(a2, b[:])
			}
		case 318: // getrandom
			m.write(a0, make([]byte, a1))
			ret = a1
		case 89, 267, 2, 257: // readlink, readlinkat, open, openat
			ret = enoent
		default:
			ret = enosys
		}
		g[0] = ret
	}
}

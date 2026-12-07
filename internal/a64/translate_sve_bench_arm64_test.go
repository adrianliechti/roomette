package a64

import (
	"bytes"
	"debug/elf"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The workloads of examples/bench/simd, built for ARMv8 and for SVE
// (build.sh), as static Linux programs that run here without a kernel: the
// test is the kernel for the few system calls that glibc's start and printf
// make. Each runs through the engine and the reference for what it leaves,
// and the SVE build's time is set against the ARMv8 build's.
//
//	ROOMETTE_SIMD_DIR=dir go test -run SVEWorkloads -v
//
// ROOMETTE_SIMD_ONLY names the workloads to run, separated by commas, and
// ROOMETTE_SIMD_ROUNDS how often each runs. The time is the processor's of
// the thread that runs it, which other programs on the host change less
// than the time that passes.

// A userProc is a static program in a machine of its own.
type userProc struct {
	m        *machine
	mapped   map[uint64]bool
	brk, top uint64 // the end of the heap, and of the mappings above it
	out      bytes.Buffer
	exited   bool
	status   uint64
	unknown  map[uint64]int // system calls that are not here
}

const (
	userStack = 0x7fff0000 // the top of the stack
	userMmap  = 0x40000000 // where anonymous mappings start
	hwcapSVE  = 1 << 22
	// FP, ASIMD, AES, PMULL, SHA1, SHA2, CRC32, ATOMICS, FPHP and
	// ASIMDHP, ASIMDDP.
	hwcapBase = 1<<0 | 1<<1 | 1<<3 | 1<<4 | 1<<5 | 1<<6 | 1<<7 | 1<<8 | 1<<9 | 1<<10 | 1<<20
)

func newUserProc(t testing.TB) *userProc {
	m := &machine{t: t, ram: make([]byte, 160<<20), next: testPGD + 0x1000}
	e, err := New(m.ram, 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	e.Stats.Steps = map[uint32]uint64{}
	e.Stats.StepWords = map[uint32]uint64{}
	m.e = e
	e.PGD = testPGD
	le.PutUint64(m.ram[testCPU+cpuPGD:], testPGD)
	return &userProc{m: m, mapped: map[uint64]bool{}, unknown: map[uint64]int{}}
}

// page maps the page of va, if it is not mapped yet, and returns where in
// memory the byte at va is.
func (p *userProc) page(va uint64, flags uint64) []byte {
	if !p.mapped[va>>12] {
		p.m.mapPage(va&^0xfff, flags)
		p.mapped[va>>12] = true
	}
	ppn, ok := p.m.e.Walk(va, pteV)
	if !ok {
		p.m.t.Fatalf("%#x is not mapped", va)
	}
	return p.m.ram[ppn<<12|va&0xfff : ppn<<12+4096]
}

// copyIn writes b at va, which is mapped.
func (p *userProc) copyIn(va uint64, b []byte) {
	for len(b) > 0 {
		n := copy(p.page(va, pteR|pteW|pteD), b)
		va, b = va+uint64(n), b[n:]
	}
}

// copyOut reads n bytes at va.
func (p *userProc) copyOut(va, n uint64) []byte {
	var b []byte
	for n > 0 {
		pg := p.page(va, pteR|pteW|pteD)
		k := min(n, uint64(len(pg)))
		b = append(b, pg[:k]...)
		va, n = va+k, n-k
	}
	return b
}

// load maps the program in path and its stack, with argv and the auxiliary
// vector that a kernel would give it.
func (p *userProc) load(path string, hwcap uint64, argv ...string) {
	t := p.m.t
	f, err := elf.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if f.Machine != elf.EM_AARCH64 || f.Type != elf.ET_EXEC {
		t.Fatalf("%s: not a static AArch64 executable", path)
	}
	var phdr, end uint64
	for _, s := range f.Progs {
		if s.Type == elf.PT_PHDR {
			phdr = s.Vaddr
		}
		if s.Type != elf.PT_LOAD {
			continue
		}
		flags := uint64(pteR)
		if s.Flags&elf.PF_X != 0 {
			flags |= pteX
		}
		if s.Flags&elf.PF_W != 0 {
			flags |= pteW | pteD
		}
		for va := s.Vaddr &^ 0xfff; va < s.Vaddr+s.Memsz; va += 4096 {
			p.page(va, flags)
		}
		data := make([]byte, s.Filesz)
		if _, err := s.ReadAt(data, 0); err != nil {
			t.Fatal(err)
		}
		for i := uint64(0); i < s.Filesz; {
			pg := p.page(s.Vaddr+i, flags)
			i += uint64(copy(pg, data[i:]))
		}
		if s.Off == 0 && phdr == 0 {
			phdr = s.Vaddr + 64
		}
		end = max(end, s.Vaddr+s.Memsz)
	}
	p.brk = (end + 0xfff) &^ 0xfff
	p.top = userMmap
	for va := uint64(userStack - 1<<20); va < userStack; va += 4096 {
		p.page(va, pteR|pteW|pteD)
	}
	// The strings, then argc, argv, the environment and the auxiliary
	// vector.
	sp := uint64(userStack - 4096)
	var ptrs []uint64
	for _, a := range append(argv, "") {
		sp -= uint64(len(a) + 1)
		p.copyIn(sp, append([]byte(a), 0))
		ptrs = append(ptrs, sp)
	}
	random := sp - 16
	p.copyIn(random, []byte("0123456789abcdef"))
	stack := []uint64{uint64(len(argv))}
	stack = append(stack, ptrs[:len(argv)]...)
	stack = append(stack, 0, 0) // argv's end, and an empty environment
	stack = append(stack,
		3, phdr, 4, 56, 5, uint64(len(f.Progs)), 6, 4096, 7, 0, 8, 0, 9, f.Entry,
		11, 0, 12, 0, 13, 0, 14, 0, 16, hwcap, 17, 100, 23, 0, 25, random, 26, 0,
		31, ptrs[0], 0, 0)
	sp = (random - 8*uint64(len(stack))) &^ 15
	for i, v := range stack {
		p.copyIn(sp+8*uint64(i), le.AppendUint64(nil, v))
	}
	regs := p.m.ram[testRegs:][:regsFrame]
	clear(regs)
	le.PutUint64(regs[RegSP:], sp)
	le.PutUint64(regs[RegPC:], f.Entry)
}

// syscall makes the system call that the program stopped at.
func (p *userProc) syscall() {
	regs := p.m.ram[testRegs:]
	arg := func(k int) uint64 { return le.Uint64(regs[8*k:]) }
	ret := func(v int64) { le.PutUint64(regs, uint64(v)) }
	const enosys, enoent, enotty = -38, -2, -25
	switch n := arg(8); n {
	case 64: // write
		p.out.Write(p.copyOut(arg(1), arg(2)))
		ret(int64(arg(2)))
	case 66: // writev
		total := uint64(0)
		for k := uint64(0); k < arg(2); k++ {
			iov := p.copyOut(arg(1)+16*k, 16)
			base, n := le.Uint64(iov), le.Uint64(iov[8:])
			p.out.Write(p.copyOut(base, n))
			total += n
		}
		ret(int64(total))
	case 93, 94: // exit, exit_group
		p.exited, p.status = true, arg(0)
	case 214: // brk
		if to := arg(0); to > p.brk {
			for va := p.brk; va < to; va += 4096 {
				p.page(va, pteR|pteW|pteD)
			}
			p.brk = (to + 0xfff) &^ 0xfff
			ret(int64(to))
			return
		}
		ret(int64(p.brk))
	case 222: // mmap: anonymous memory alone
		if arg(4) != ^uint64(0) && arg(3)&0x20 == 0 {
			ret(enosys)
			return
		}
		at, size := p.top, (arg(1)+0xfff)&^0xfff
		for va := at; va < at+size; va += 4096 {
			p.page(va, pteR|pteW|pteD)
		}
		p.top += size
		ret(int64(at))
	case 160: // uname
		var u [6 * 65]byte
		for k, s := range []string{"Linux", "roomette", "6.12.0", "#1", "aarch64", ""} {
			copy(u[65*k:], s)
		}
		p.copyIn(arg(0), u[:])
		ret(0)
	case 278: // getrandom
		b := make([]byte, arg(1))
		for i := range b {
			b[i] = byte(i*131 + 7)
		}
		p.copyIn(arg(0), b)
		ret(int64(arg(1)))
	case 79, 80: // newfstatat, fstat: a file of 4 KiB blocks
		var st [128]byte
		le.PutUint32(st[16:], 0o100644)
		le.PutUint32(st[56:], 4096)
		at := arg(1)
		if n == 79 {
			at = arg(2)
		}
		p.copyIn(at, st[:])
		ret(0)
	case 113: // clock_gettime
		p.copyIn(arg(1), make([]byte, 16))
		ret(0)
	case 29: // ioctl: no terminal
		ret(enotty)
	case 78: // readlinkat
		ret(enoent)
	case 96, 172, 178: // set_tid_address, getpid, gettid
		ret(1)
	case 99, 215, 226, 134, 135, 131: // set_robust_list, munmap, mprotect, signals
		ret(0)
	default:
		p.unknown[n]++
		ret(enosys)
	}
}

// threadTime is the processor time of the calling thread.
func threadTime() time.Duration {
	var ru syscall.Rusage
	syscall.Getrusage(1, &ru) // RUSAGE_THREAD
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// run runs the program until it exits, through the engine if translate,
// with the guest features isa, and returns the time it took the thread.
func (p *userProc) run(translate bool, isa uint64) time.Duration {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	m, t := p.m, p.m.t
	m.e.PGD = testPGD
	c := m.ram[testCPU:][:64]
	ref := NewInterpreter(m.ram, m.e)
	if !translate {
		ref = NewInterpreter(m.ram, nil)
	}
	ref.SetISA(isa)
	began := threadTime()
	fresh := true
	for !p.exited {
		if le.Uint64(c[CPUBudget:]) == 0 {
			le.PutUint64(c[CPUBudget:], 1<<22)
		}
		var ev int
		if translate {
			steps, event := m.e.Run(testCPU, testRegs, fresh)
			ev = event
			if ev < 0 {
				ev = ref.Run(testCPU, testRegs, steps)
			}
		} else {
			ev = ref.Run(testCPU, testRegs, 1<<22)
		}
		fresh = false
		switch ev {
		case EvBudget:
		case EvSyscall:
			p.syscall()
			fresh = true
		default:
			t.Fatalf("event %d at %#x: %x", ev, m.pc(), m.ram[testCPU+CPUEvent:][:24])
		}
	}
	return threadTime() - began
}

// A simdRun is how a workload went once.
type simdRun struct {
	took   time.Duration
	out    string
	steps  uint64 // instructions left to the reference
	why    [4]uint64
	words  map[uint32]uint64
	insts  uint64 // translated
	misses uint64
	enters uint64
	blocks uint64
}

func runSIMD(t *testing.T, path string, hwcap uint64, translate bool, isa uint64, workload string) simdRun {
	p := newUserProc(t)
	p.load(path, hwcap, "simd", workload)
	if dump := os.Getenv("ROOMETTE_SIMD_DUMP"); dump != "" {
		// The host code of the blocks that start at a pc, which
		// ROOMETTE_SIMD_DUMP names as pc=file.
		var pc uint64
		file := ""
		fmt.Sscanf(strings.Replace(dump, "=", " ", 1), "%x %s", &pc, &file)
		e, last, want := p.m.e, p.m.e.pos, p.copyOut(pc&^0xfff, 4096)
		e.covers = func(page []byte, from, _ int) {
			if uint64(from) == pc&0xfff && bytes.Equal(page, want) && strings.Contains(path, os.Getenv("ROOMETTE_SIMD_DUMP_OF")) {
				os.WriteFile(file, e.code[last:e.pos], 0o644)
			}
			last = e.pos
		}
	}
	took := p.run(translate, isa)
	r := simdRun{took: took, out: strings.TrimSpace(p.out.String()), why: p.m.e.Stats.Why, words: p.m.e.Stats.StepWords, insts: p.m.e.Stats.Insts, misses: p.m.e.Stats.Misses, enters: p.m.e.Stats.Enters, blocks: p.m.e.Stats.Blocks}
	for _, n := range p.m.e.Stats.Steps {
		r.steps += n
	}
	if p.status != 0 && workload != "none" {
		t.Logf("%s %s: exit status %d, system calls not made: %v, output %q", filepath.Base(path), workload, p.status, p.unknown, r.out)
	}
	return r
}

func TestSVEWorkloads(t *testing.T) {
	dir := os.Getenv("ROOMETTE_SIMD_DIR")
	if dir == "" {
		t.Skip("ROOMETTE_SIMD_DIR names no directory with simd-arm64-v8 and simd-arm64-sve")
	}
	v8, sve := filepath.Join(dir, "simd-arm64-v8"), filepath.Join(dir, "simd-arm64-sve")
	workloads := []string{"dot", "saxpy", "isum", "histogram", "matmul", "memcpy", "strlen", "memchr"}
	if only := os.Getenv("ROOMETTE_SIMD_ONLY"); only != "" {
		workloads = strings.Split(only, ",")
	}
	rounds := 3
	fmt.Sscan(os.Getenv("ROOMETTE_SIMD_ROUNDS"), &rounds)
	isa := SupportedISA
	for _, w := range workloads {
		// The ARMv8 build, and the SVE build; the C library's functions
		// are glibc's choice by HWCAP_SVE, of the ARMv8 build.
		type variant struct {
			name  string
			path  string
			hwcap uint64
		}
		vs := []variant{{"v8", v8, hwcapBase}, {"sve", sve, hwcapBase | hwcapSVE}}
		switch w {
		case "memcpy", "strlen", "memchr":
			vs = []variant{{"v8", v8, hwcapBase}, {"v8+hwcap-sve", v8, hwcapBase | hwcapSVE}}
		}
		// The best of the rounds, and of the program that stops after it
		// set its data up (workload "none"), which is taken off.
		best, setup := make([]simdRun, len(vs)), make([]simdRun, len(vs))
		for range rounds {
			// Interleaved, as the host is shared.
			for k, v := range vs {
				r := runSIMD(t, v.path, v.hwcap, true, isa, w)
				if best[k].took == 0 || r.took < best[k].took {
					best[k] = r
				}
				r = runSIMD(t, v.path, v.hwcap, true, isa, "none")
				if setup[k].took == 0 || r.took < setup[k].took {
					setup[k] = r
				}
			}
		}
		if best[0].out != best[1].out {
			t.Errorf("%s: %s prints %q, %s %q", w, vs[0].name, best[0].out, vs[1].name, best[1].out)
		}
		net := func(k int) float64 { return (best[k].took - setup[k].took).Seconds() }
		for k, v := range vs {
			t.Logf("%-10s %-13s %8.3fs (setup %.3fs) %8.3fs  %.2fx  left to the reference %d (why %v), translated %d in %d blocks, misses %d, enters %d", w, v.name, best[k].took.Seconds(),
				setup[k].took.Seconds(), net(k), net(k)/net(0), best[k].steps-setup[k].steps, best[k].why, best[k].insts, best[k].blocks, best[k].misses, best[k].enters-setup[k].enters)
			if best[k].steps-setup[k].steps > 1000 {
				type count struct {
					w uint32
					n uint64
				}
				var cs []count
				for w, n := range best[k].words {
					cs = append(cs, count{w, n})
				}
				sort.Slice(cs, func(i, j int) bool { return cs[i].n > cs[j].n })
				for _, c := range cs[:min(len(cs), 12)] {
					t.Logf("    %08x %d", c.w, c.n)
				}
			}
		}
	}
}

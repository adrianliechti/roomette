package wasm

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/adrianliechti/roomette/internal/wasm"
	"github.com/adrianliechti/roomette/internal/x64"
)

// xtFeatures are the host's features of the blocks that the tests
// translate without a host: all of them, so that every translation is made.
var xtFeatures = wasm.Features{FusedMulAdd: true}

// TestWasmTranslateAnyBytes translates blocks at every offset of pages of
// random bytes: whatever it takes or leaves, the translator must not fail.
// The blocks run in TestWasm* (GOOS=js).
func TestWasmTranslateAnyBytes(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	page := make([]byte, 4096)
	cpu := x64.New(nil, nil)
	blocks := 0
	for range 4 {
		r.Read(page)
		for off := range uint64(4096) {
			if f, n, _ := translate(cpu, page, off, nil, xtFeatures); n > 0 {
				blocks++
				_ = wasm.BlockModule([]wasm.Func{f}, 1)
			}
		}
	}
	if blocks == 0 {
		t.Errorf("no block translated")
	}
}

// BenchmarkWasmTranslate translates a block of integer instructions, one
// with a load and a store, and one of SSE.
func BenchmarkWasmTranslate(b *testing.B) {
	for _, c := range []struct {
		name string
		code []byte
	}{
		{"integer", []byte{
			0x48, 0x89, 0xca, // mov rdx, rcx
			0x48, 0x0f, 0xaf, 0xd1, // imul rdx, rcx
			0x48, 0x01, 0xd0, // add rax, rdx
			0x48, 0xff, 0xc1, // inc rcx
			0x48, 0x39, 0xf9, // cmp rcx, rdi
			0x48, 0x89, 0x43, 0x08, // mov [rbx+8], rax
			0x48, 0x8b, 0x4b, 0x10, // mov rcx, [rbx+16]
			0x48, 0x83, 0xc0, 0x01, // add rax, 1
			0x48, 0x31, 0xd2, // xor rdx, rdx
			0xc3, // ret
		}},
		{"sse", []byte{
			0x0f, 0x58, 0xc1, // addps xmm0, xmm1
			0x66, 0x0f, 0x59, 0xd3, // mulpd xmm2, xmm3
			0x66, 0x0f, 0x38, 0x00, 0xc1, // pshufb xmm0, xmm1
			0x66, 0x0f, 0xfe, 0xc1, // paddd xmm0, xmm1
			0x66, 0x0f, 0x38, 0x39, 0xc1, // pminsd xmm0, xmm1
			0xf3, 0x0f, 0x5a, 0xc1, // cvtss2sd xmm0, xmm1
			0xf2, 0x0f, 0x51, 0xc1, // sqrtsd xmm0, xmm1
			0x66, 0x0f, 0xe5, 0xc1, // pmulhw xmm0, xmm1
			0xc3, // ret
		}},
	} {
		b.Run(c.name, func(b *testing.B) {
			cpu := x64.New(nil, nil)
			page := make([]byte, 4096)
			copy(page, c.code)
			translate(cpu, page, 0, nil, xtFeatures) // the decoder's memo
			b.ReportAllocs()
			for b.Loop() {
				if _, n, _ := translate(cpu, page, 0, nil, xtFeatures); n == 0 {
					b.Fatal("not translated")
				}
			}
		})
	}
}

// TestWasmCoverage lists the instructions that the interpreter decodes and
// the translator leaves to it, among random bytes after the prefixes of
// each opcode map, with how many of each it left and an example. It runs
// with WT_COVERAGE=1.
func TestWasmCoverage(t *testing.T) {
	if os.Getenv("WT_COVERAGE") == "" {
		t.Skip("WT_COVERAGE=1 lists what the translator leaves to the interpreter")
	}
	r := rand.New(rand.NewSource(7))
	// Of x86-64-v4, with AVX-512.
	saved := x64.SupportedISA
	x64.SupportedISA |= x64.V4ISA
	defer func() { x64.SupportedISA = saved }()
	cpu := x64.New(nil, nil)
	type count struct {
		all, took int
		example   []byte
	}
	by := map[string]*count{}
	page := make([]byte, 4096)
	starts := [][]byte{{}, {0x0f}, {0x66, 0x0f}, {0xf3, 0x0f}, {0xf2, 0x0f}, {0x66, 0x0f, 0x38}, {0x66, 0x0f, 0x3a}, {0x0f, 0x38},
		{0x48}, {0x48, 0x0f}, {0xc5}, {0xc4}, {0xc4, 0xe2}, {0xc4, 0xe3}, {0xc4, 0xe1}, {0xf3, 0x48, 0x0f}, {0x66, 0x48, 0x0f}, {0x0f, 0xae}, {0x62}, {0x62}}
	for range 3000000 {
		n := copy(page, starts[r.Intn(len(starts))])
		r.Read(page[n:32])
		inst, ok := (&xwtr{cpu: cpu, code: page}).decode(0)
		if !ok {
			continue
		}
		c := by[inst.Op.String()]
		if c == nil {
			c = &count{}
			by[inst.Op.String()] = c
		}
		c.all++
		if _, k, _ := translate(cpu, page, 0, nil, xtFeatures); k > 0 {
			c.took++
		} else {
			c.example = append([]byte(nil), page[:inst.Len]...)
		}
	}
	var names []string
	for name, c := range by {
		if c.took < c.all {
			names = append(names, name)
		}
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := by[names[i]], by[names[j]]
		if a.all-a.took != b.all-b.took {
			return a.all-a.took > b.all-b.took
		}
		return names[i] < names[j]
	})
	var b strings.Builder
	for _, name := range names {
		c := by[name]
		fmt.Fprintf(&b, "%-14s %6d of %-6d % x\n", name, c.all-c.took, c.all, c.example)
	}
	t.Logf("%d ops, %d not all translated:\n%s", len(by), len(names), b.String())
}

// A block that branches back to its start is translated twice, the second
// time as a loop, whose code is a little larger: where the first reaches
// the branch just below the most code that a block has, the second is as
// long all the same.
func TestWasmLoopAtCodeLimit(t *testing.T) {
	cpu := x64.New(nil, nil)
	for n := 40; n <= 56; n++ {
		code := bytes.Repeat([]byte{0x0f, 0x58, 0xe5}, n) // addps xmm4, xmm5
		code = append(code, 0xff, 0xc9, 0x0f, 0x85)       // dec ecx; jnz start
		code = binary.LittleEndian.AppendUint32(code, uint32(-(len(code) + 4)))
		page := make([]byte, 4096)
		copy(page, code)
		func() {
			defer func() {
				if e := recover(); e != nil {
					t.Errorf("a loop of %d addps: %v", n, e)
				}
			}()
			translate(cpu, page, 0, nil, xtFeatures)
		}()
	}
}

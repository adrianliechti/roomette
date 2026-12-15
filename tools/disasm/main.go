//go:build arm64 || amd64

// Disasm shows the machine code that Roomette's runtime compiles a
// function of the kernel to, for this host's processor, with each
// instruction of the WebAssembly body above the code that it became: to
// see what the compiler makes of the functions that a profile (tools/profile)
// finds hot.
//
//	go run ./tools/disasm chacha_block_generic
//	go run ./tools/disasm -kernel bundle/roomette32.wasm -memory 1024 memset
//	go run ./tools/disasm -find copy_to   # the functions whose names have it
//	GOARCH=amd64 go run ./tools/disasm memset   # x86-64's, under Rosetta 2
//
// The code is the function's alone, as it would be compiled for a memory
// of -memory MiB: its calls are not linked, and name their targets instead.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/adrianliechti/roomette/internal/kernel"
)

func main() {
	path := flag.String("kernel", "bundle/roomette.wasm", "the kernel")
	memory := flag.Uint64("memory", 1024, "the guest memory, in MiB, that the code is for")
	find := flag.String("find", "", "list the functions whose names contain this")
	flag.Parse()
	b, err := os.ReadFile(*path)
	if err != nil {
		fail(err)
	}
	m, err := kernel.Decode(b)
	if err != nil {
		fail(err)
	}
	if *find != "" {
		for fn := m.ImportedFuncs; fn < len(m.Funcs); fn++ {
			if name := m.FuncName(fn); strings.Contains(name, *find) {
				fmt.Printf("%6d  %s\n", fn, name)
			}
		}
		return
	}
	if flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: disasm [-kernel FILE] [-memory MiB] function... (names, or numbers)")
		os.Exit(2)
	}
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	for _, a := range flag.Args() {
		fn := m.FuncIndex(a)
		if n, err := strconv.Atoi(a); err == nil {
			fn = n
		}
		if fn < 0 {
			fail(fmt.Errorf("no function %q (try -find)", a))
		}
		if err := m.Disassemble(w, fn, *memory<<20); err != nil {
			fail(err)
		}
		fmt.Fprintln(w)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "disasm:", err)
	os.Exit(1)
}

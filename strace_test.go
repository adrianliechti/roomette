//go:build arm64 || amd64

package roomette

import (
	"bufio"
	"encoding/binary"
	"strings"
	"testing"
)

// TestTracer has the tracer print calls of both guest architectures from
// register frames that it is given, as a guest's CPU leaves them.
func TestTracer(t *testing.T) {
	ram := make([]byte, 1<<16)
	var out strings.Builder
	tr := &tracer{w: bufio.NewWriter(&out), ram: ram, calls: map[uint64]*traced{}, tasks: map[uint64]int{}}
	put := func(at uint64, v uint64) { binary.LittleEndian.PutUint64(ram[at:], v) }
	minus := func(n int64) uint64 { return uint64(n) }
	atFDCWD, enoent := minus(-100), minus(-2)
	const cpu, a64, x86 = 0, 0x1000, 0x2000

	// openat(AT_FDCWD, path, O_RDONLY, 0) on AArch64, which fails; the
	// path is at an address that no page table maps.
	put(a64+a64X8, 56)
	put(a64+a64X0, atFDCWD)
	put(a64+a64X0+8, 0x400000)
	put(a64+a64X0+16, 0)
	put(a64+a64PC, 0x4004)
	tr.left(cpu, a64, false, kwSyscall)
	// write(1, buf, 5) on x86-64, which a signal's handler interrupts.
	put(x86+x64RAX, 1)
	put(x86+8*7, 1)
	put(x86+8*6, 0x7000)
	put(x86+8*2, 5)
	put(x86+x64RIP, 0x5002)
	tr.left(cpu, x86, true, kwSyscall)
	if out.Len() != 0 {
		t.Fatalf("printed before the calls returned: %q", out.String())
	}
	put(a64+a64X0, enoent)
	tr.resume(a64)
	put(x86+x64RIP, 0x9000)
	tr.resume(x86)
	// exit_group is printed at once.
	put(a64+a64X8, 94)
	put(a64+a64X0, 3)
	tr.left(cpu, a64, false, kwSyscall)
	// An event that is no call prints nothing.
	tr.left(cpu, x86, true, 2)
	tr.resume(x86)

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	want := []string{
		`[task 1] arm64 openat(-100, 0x400000, 0, 0) = -1 ENOENT <`,
		`[task 2] x86-64 write(1, 0x7000, 5) = ? (goes on at 0x9000) <`,
		`[task 1] arm64 exit_group(3) = ? <`,
	}
	if len(lines) != len(want) {
		t.Fatalf("got %d lines:\n%s", len(lines), out.String())
	}
	for i, w := range want {
		if !strings.HasPrefix(lines[i], w) {
			t.Errorf("line %d: %q, want %q...", i, lines[i], w)
		}
	}
}

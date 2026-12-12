package roomette

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// Kernel memory that user space maps (testdata/usermap.c), each in a guest
// of its own:
//
//   - bpf: mmapable BPF arrays, which the kernel's vmalloc_user() makes, are
//     mapped, written through the mapping and the system call, unmapped and
//     closed, and anonymous memory taken the moment after keeps its pattern.
//     A flat vmalloc made them a kmalloc() with no reference count, which
//     munmap() freed under the map.
//   - packet: a packet ring whose blocks the free lists do not have comes
//     from its fallback, which must map: a kmalloc() did not.
//   - ringbuf: a BPF ring buffer, which aliases pages, fails with EOPNOTSUPP
//     and no warning.
//   - devmem: /dev/mem maps the guest's memory and nothing else. A mapping
//     past it trapped the machine once the kernel read it.
//
// The kernel's log may have no warning.
func TestGuestUserMappings(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	elf, err := os.ReadFile("testdata/usermap-arm64.elf")
	if err != nil {
		t.Fatal(err)
	}
	for _, what := range []string{"bpf", "packet", "ringbuf", "devmem"} {
		t.Run(what, func(t *testing.T) {
			files := map[string][]byte{"usermap": elf, "init": []byte(`#!/bin/busybox sh
B=/bin/busybox
$B mkdir -p /proc
$B mount -t proc proc /proc
/usermap ` + what + `; echo "USERMAP-EXIT $?"
$B dmesg | $B grep -E "WARNING:|BUG:|Bad page|Oops|cut here" | $B sed "s/^/KMSG /"
exec $B poweroff -f
`)}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			var console bytes.Buffer
			err := Run(ctx, Config{Kernel: Bundle, Console: &console, InitFiles: files, Memory: 256 << 20, CPUs: 2})
			out := strings.ReplaceAll(console.String(), "\r", "")
			if err != nil || !strings.Contains(out, "USERMAP-EXIT 0\n") || !strings.Contains(out, what+" OK\n") {
				t.Fatalf("%v\n%s", err, out)
			}
			// The console is quiet: the kernel's warnings are in its log.
			if strings.Contains(out, "KMSG ") {
				t.Errorf("kernel warnings\n%s", out)
			}
		})
	}
}

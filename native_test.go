package roomette

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/accel"
)

// A guest prints the same on translated code as on the Go interpreter: integer and
// floating-point code, memory, pipes, processes and a checksum of each
// result.
func TestNative(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	if !nativeAvailable() {
		t.Skip("no native tier on this host")
	}
	const script = `#!/bin/busybox sh
B=/bin/busybox
$B mount -t devtmpfs dev /dev
$B mount -t tmpfs tmp /tmp
i=0; while [ $i -lt 3000 ]; do i=$((i+1)); done; echo "loop $i"
$B seq 20000 | $B sort -r | $B md5sum
$B seq 50000 | $B gzip | $B gunzip | $B md5sum
$B head -c 3000000 /dev/zero | $B sha256sum
$B awk 'BEGIN { for (i = 1; i <= 20000; i++) s += sqrt(i) * 1.5 / (i % 7 + 1); printf "%.6f\n", s }'
i=0; while [ $i -lt 20 ]; do $B true; i=$((i+1)); done; echo "spawned $i"
exec $B poweroff -f
`
	boot := func(debug string) string {
		t.Setenv("ROOMETTE_DEBUG", debug)
		// The interpreted checksum workload takes over three minutes under -race.
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
		defer cancel()
		var console bytes.Buffer
		err := Run(ctx, Config{Kernel: Bundle, Accelerator: accel.None, Console: &console, InitFiles: map[string][]byte{"init": []byte(script)}})
		if err != nil {
			t.Fatalf("ROOMETTE_DEBUG=%q: %v\n%s", debug, err, console.String())
		}
		// The kernel's own last line has a time in it.
		out, _, _ := strings.Cut(console.String(), "[ ")
		return out
	}
	want, got := boot("interpret=all"), boot("")
	if !strings.Contains(want, "spawned 20") {
		t.Fatalf("the guest did not finish:\n%s", want)
	}
	if got != want {
		t.Fatalf("translated:\n%s\ninterpreted:\n%s", got, want)
	}
}

// The instruction tests of unkernel (test/guest/a64 there: one hash for each
// form of an instruction over edge and random operands, flags and FPSR
// included) print the same on translated code as on the Go interpreter. They are static
// AArch64 Linux programs that this repository does not carry: build them
// with any AArch64 C compiler, as build.zig there does, and name their
// directory in ROOMETTE_A64_TESTS.
//
// testdata/jittest.c is this repository's own, a guest that rewrites code
// which it runs. It joins the others if it is built into their directory.
func TestNativeInstructions(t *testing.T) {
	dir := os.Getenv("ROOMETTE_A64_TESTS")
	if dir == "" || testing.Short() {
		t.Skip("ROOMETTE_A64_TESTS names no directory of test programs")
	}
	if !nativeAvailable() {
		t.Skip("no native tier on this host")
	}
	files := map[string][]byte{}
	var script strings.Builder
	script.WriteString("#!/bin/busybox sh\nB=/bin/busybox\n$B mount -t tmpfs tmp /tmp\n")
	names := []string{"inttest", "fptest", "simdtest v", "simdfptest v", "simdmovetest", "atomictest", "lsetest", "cryptotest"}
	if _, err := os.Stat(filepath.Join(dir, "jittest")); err == nil {
		names = append(names, "jittest")
	}
	for _, name := range names {
		program, _, _ := strings.Cut(name, " ")
		data, err := os.ReadFile(filepath.Join(dir, program))
		if err != nil {
			t.Fatal(err)
		}
		files[program] = data
		script.WriteString("/" + name + " > /tmp/out 2>&1; echo \"" + name + ": status $?, $($B wc -l < /tmp/out) lines, $($B md5sum < /tmp/out)\"\n")
	}
	script.WriteString("exec $B poweroff -f\n")
	files["init"] = []byte(script.String())
	boot := func(debug string) string {
		t.Setenv("ROOMETTE_DEBUG", debug)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		var console bytes.Buffer
		if err := Run(ctx, Config{Kernel: Bundle, Accelerator: accel.None, Console: &console, InitFiles: files}); err != nil {
			t.Fatalf("ROOMETTE_DEBUG=%q: %v\n%s", debug, err, console.String())
		}
		out, _, _ := strings.Cut(console.String(), "[ ")
		return out
	}
	want, got := boot("interpret=all"), boot("")
	if strings.Count(want, "status 0") != len(names) {
		t.Fatalf("the tests did not all pass on the reference:\n%s", want)
	}
	if got != want {
		t.Fatalf("translated:\n%s\ninterpreted:\n%s", got, want)
	}
}

package roomette

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// The vDSO of both architectures (testdata/clock.c), on one CPU and on
// several: its clocks lie between the system calls' and make none, the
// monotonic clock goes back for no CPU, and a time namespace's offset
// applies.
func TestGuestClock(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	files := map[string][]byte{"init": []byte(`#!/bin/busybox sh
/bin/busybox mount -t proc proc /proc
for p in arm64 amd64; do /clock-$p || echo "FAILED $p: $?"; done
echo CLOCK-DONE
exec /bin/busybox poweroff -f
`)}
	for _, name := range []string{"arm64", "amd64"} {
		elf, err := os.ReadFile("testdata/clock-" + name + ".elf")
		if err != nil {
			t.Fatal(err)
		}
		files["clock-"+name] = elf
	}
	for _, cpus := range []int{1, 4} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		var console bytes.Buffer
		err := Run(ctx, Config{Kernel: Bundle, CPUs: cpus, Console: &console, InitFiles: files})
		cancel()
		out := strings.ReplaceAll(console.String(), "\r", "")
		if err != nil || strings.Count(out, "clock ok\n") != 2 || strings.Contains(out, "FAIL") || !strings.Contains(out, "CLOCK-DONE") {
			t.Fatalf("%d CPUs: %v\n%s", cpus, err, out)
		}
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "clock_gettime: ") {
				t.Logf("%d CPUs: %s", cpus, line)
			}
		}
	}
}

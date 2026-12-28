package roomette

import (
	"bytes"
	"context"
	"math/bits"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/internal/x64"
)

// A backend whose clock is the CPU's counter times a constant. All programs
// run translated, which read the counter as they would directly.
type counterVM struct {
	testVM
	scale uint64
	asked int
}

func (v *counterVM) CanSwitch() bool { return true }

func (v *counterVM) NativeCounter() uint64 {
	v.asked++
	return v.scale
}

func (v *counterVM) open(ctx context.Context, cfg accel.Config) (accel.VM, error) {
	v.config = cfg
	return v, nil
}

// The clocks of both architectures' vDSOs lie between the system calls' also
// where the x86-64 one makes the time of the CPU's own counter, whose rate the
// kernel's command line has. TestGuestClock is the same without.
func TestGuestCounter(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	from, start := x64.Counter(), time.Now()
	time.Sleep(50 * time.Millisecond)
	ticks, took := x64.Counter()-from, uint64(time.Since(start))
	scale, _ := bits.Div64(took>>32, took<<32, ticks)
	for _, scale := range []uint64{scale, 0} {
		vm := counterVM{scale: scale}
		cfg := acceleratorConfig(t, vm.open)
		cfg.InitFiles = map[string][]byte{"init": []byte(`#!/bin/busybox sh
/bin/busybox mount -t proc proc /proc
for p in arm64 amd64; do /clock-$p || echo "FAILED $p: $?"; done
a=$(/bin/busybox date +%s); /bin/busybox sleep 1; b=$(/bin/busybox date +%s)
echo "slept $((b - a))"
/bin/busybox cat /proc/cmdline
exec /bin/busybox poweroff -f
`)}
		for _, name := range []string{"arm64", "amd64"} {
			elf, err := os.ReadFile("testdata/clock-" + name + ".elf")
			if err != nil {
				t.Fatal(err)
			}
			cfg.InitFiles["clock-"+name] = elf
		}
		var console bytes.Buffer
		cfg.Console = &console
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		err := Run(ctx, cfg)
		cancel()
		out := strings.ReplaceAll(console.String(), "\r", "")
		if err != nil || strings.Count(out, "clock ok\n") != 2 || strings.Contains(out, "FAIL") ||
			!strings.Contains(out, "slept 1\n") && !strings.Contains(out, "slept 2\n") {
			t.Fatalf("scale %d: %v\n%s", scale, err, out)
		}
		if vm.asked != 1 || strings.Count(out, " kw.tsc=") != map[bool]int{false: 1, true: 2}[scale != 0] {
			t.Fatalf("scale %d: asked %d times\n%s", scale, vm.asked, out)
		}
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "clock_gettime: ") {
				t.Logf("scale %d: %s", scale, line)
			}
		}
	}
}

package roomette

import (
	"bytes"
	"context"
	"io"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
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
	for _, cpus := range testCPUs(1, 4) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		var console bytes.Buffer
		err := Run(ctx, Config{Kernel: Bundle, Accelerator: testAccelerator, CPUs: cpus, Console: &console, InitFiles: files})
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

// The guest's wall clock follows the host's when that moves against the
// counter, as it does where the host slept or its clock was set: forward
// and back, within a second or two, on one CPU and on several.
func TestGuestClockFollowsHost(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	var offset atomic.Int64
	wallClock = func() int64 { return time.Now().UnixNano() + offset.Load() }
	t.Cleanup(func() { wallClock = func() int64 { return time.Now().UnixNano() } })
	// The guest waits on its console for the host to move its clock, then
	// for its own to follow, for at most five seconds.
	const init = `#!/bin/busybox sh
B=/bin/busybox
$B mount -t proc proc /proc
b=$($B date +%s)
echo "before $b"
read -r _
i=0; while [ $($B date +%s) -lt $((b + 10000)) ] && [ $i -lt 50 ]; do $B sleep 0.1; i=$((i+1)); done
echo "ahead $(($($B date +%s) - b))"
read -r _
i=0; while [ $($B date +%s) -gt $((b + 100)) ] && [ $i -lt 50 ]; do $B sleep 0.1; i=$((i+1)); done
echo "behind $(($($B date +%s) - b))"
$B dmesg | $B grep "wall clock"
exec $B poweroff -f
`
	for _, cpus := range []int{1, 2} {
		offset.Store(0)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		input, typed := io.Pipe()
		var out liveConsole
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, Config{Kernel: Bundle, CPUs: cpus, Console: &out, ConsoleInput: input,
				InitFiles: map[string][]byte{"init": []byte(init)}})
		}()
		// Each step waits for the guest's line, moves the host's clock and
		// lets the guest go on.
		// The guest may write the line and end between a look and the
		// wait: once it ended, one more look.
		seen := func(prefix string) int {
			var ended chan error
			for {
				for line := range strings.SplitSeq(strings.ReplaceAll(out.String(), "\r", ""), "\n") {
					if v, ok := strings.CutPrefix(line, prefix+" "); ok {
						n, err := strconv.Atoi(v)
						if err == nil {
							return n
						}
					}
				}
				if ended != nil {
					t.Fatalf("%d CPUs: the guest ended before %q: %v\n%s", cpus, prefix, <-ended, out.String())
				}
				select {
				case err := <-done:
					done <- err // for the wait after the last line
					ended = done
				case <-time.After(10 * time.Millisecond):
				}
			}
		}
		seen("before")
		offset.Store(int64(3 * time.Hour))
		typed.Write([]byte("\n"))
		ahead := seen("ahead")
		offset.Store(int64(-time.Hour))
		typed.Write([]byte("\n"))
		behind := seen("behind")
		err := <-done
		cancel()
		typed.Close()
		t.Logf("%d CPUs: %d s ahead, %d s behind\n%s", cpus, ahead, behind, out.String())
		if err != nil {
			t.Fatalf("%d CPUs: %v", cpus, err)
		}
		if ahead < 3*3600 || ahead > 3*3600+10 {
			t.Errorf("%d CPUs: %d s ahead after the host's clock went 3 hours forward", cpus, ahead)
		}
		if behind < -3600 || behind > -3600+20 {
			t.Errorf("%d CPUs: %d s from the start after the host's clock went an hour back", cpus, behind)
		}
	}
}

// The guest's wall clock is the host's from the start of boot on: the
// kernel sets it once, and its clock loses nothing of the time that it
// takes to boot, on one CPU and on several, which it brings up meanwhile.
func TestGuestClockAtBoot(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	const init = `#!/bin/busybox sh
i=0; while [ $i -lt 50 ]; do /bin/busybox adjtimex; i=$((i+1)); done
exec /bin/busybox poweroff -f
`
	for _, cpus := range testCPUs(1, 4) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		out := clockConsole{behind: time.Hour}
		err := Run(ctx, Config{Kernel: Bundle, CPUs: cpus, Console: &out,
			InitFiles: map[string][]byte{"init": []byte(init)}})
		cancel()
		if err != nil || out.read < 50 {
			t.Fatalf("%d CPUs: %v, and the guest read its clock %d times\n%s", cpus, err, out.read, out.text.String())
		}
		// What is left is how long a line takes from the guest's reading
		// the clock to here, the least of fifty.
		t.Logf("%d CPUs: the guest's wall clock is at most %v behind the host's", cpus, out.behind)
		if out.behind > 2*time.Millisecond || out.behind < -time.Millisecond {
			t.Errorf("%d CPUs: the guest's wall clock is %v behind the host's", cpus, out.behind)
		}
	}
}

// A clockConsole reads the times that the guest's adjtimex prints, and
// keeps the least that one was behind the host's clock when it came.
type clockConsole struct {
	text   bytes.Buffer
	line   []byte
	sec    int64
	read   int
	behind time.Duration
}

func (c *clockConsole) Write(p []byte) (int, error) {
	now := wallClock()
	c.text.Write(p)
	for _, b := range p {
		if b != '\n' {
			c.line = append(c.line, b)
			continue
		}
		name, value, _ := strings.Cut(strings.TrimSpace(string(c.line)), ":")
		c.line = c.line[:0]
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil {
			continue
		}
		switch name {
		case "time.tv_sec":
			c.sec = n
		case "time.tv_usec":
			c.read++
			c.behind = min(c.behind, time.Duration(now-c.sec*1e9-n*1e3))
		}
	}
	return len(p), nil
}

// An interrupt that the host raised before its driver had a handler is
// taken once the driver has one (irq_retrigger): irqClock raised before
// the kernel starts, as by a host that slept while the kernel booted,
// reaches wasm-clock's handler once.
func TestGuestEarlyInterrupt(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	earlyIRQs = irqClock
	t.Cleanup(func() { earlyIRQs = 0 })
	const init = `#!/bin/busybox sh
/bin/busybox mount -t proc proc /proc
/bin/busybox grep wasm-clock /proc/interrupts
exec /bin/busybox poweroff -f
`
	for _, cpus := range []int{1, 2} {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		var console bytes.Buffer
		err := Run(ctx, Config{Kernel: Bundle, CPUs: cpus, Console: &console,
			InitFiles: map[string][]byte{"init": []byte(init)}})
		cancel()
		out := strings.ReplaceAll(console.String(), "\r", "")
		if err != nil {
			t.Fatalf("%d CPUs: %v\n%s", cpus, err, out)
		}
		taken := -1
		for line := range strings.SplitSeq(out, "\n") {
			if f := strings.Fields(line); len(f) > 2 && f[0] == "12:" && f[len(f)-1] == "wasm-clock" {
				taken = 0
				for _, n := range f[1:] {
					v, err := strconv.Atoi(n)
					if err != nil {
						break
					}
					taken += v
				}
			}
		}
		if taken != 1 {
			t.Errorf("%d CPUs: wasm-clock took %d interrupts, want 1\n%s", cpus, taken, out)
		}
	}
}

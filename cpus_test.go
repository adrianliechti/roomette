package roomette

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/accel"
)

// testAccelerator is what the guests of some tests run with, if it is set
// (TestGuestHypervisor).
var testAccelerator accel.Backend

// testCPUs is the numbers of CPUs that such a test has its guests run on:
// one, with an accelerator.
func testCPUs(cpus ...int) []int {
	if testAccelerator != nil {
		return []int{1}
	}
	return cpus
}

// The guest has as many CPUs as Config.CPUs asks for, if its kernel is for
// several, and its programs run on all of them: of both architectures, and
// with the right results.
func TestGuestCPUs(t *testing.T) {
	for _, cpus := range []int{-1, MaxCPUs + 1} {
		if err := Run(t.Context(), Config{Kernel: Bundle, CPUs: cpus}); err == nil {
			t.Errorf("%d CPUs: no error", cpus)
		}
	}
	if err := Run(t.Context(), Config{Kernel: Bundle32, CPUs: 2}); err == nil {
		t.Error("two CPUs for a kernel for one: no error")
	}
	if testing.Short() {
		t.Skip("guest boot")
	}
	// Eight jobs at a time, each a pipe between two programs, and the
	// x86-64 probe beside them: more than the CPUs, so that tasks wait for
	// one and move between them. The digest is that of 3 MiB of zeros.
	const digest = "1e5f8def40bb0cb0f7156b9c2bab9efb49cfb699"
	script := `#!/bin/busybox sh
B=/bin/busybox
$B mount -t proc proc /proc
$B mount -t devtmpfs dev /dev
echo CPUS=$($B nproc)
for i in 1 2 3 4 5 6 7 8; do
	($B head -c 3145728 /dev/zero | $B sha1sum | $B cut -c1-40 > /tmp.$i; /probe > /probe.$i; echo " exit=$?" >> /probe.$i) &
done
wait
$B cat /tmp.* | $B sort | $B uniq -c
$B cat /probe.* | $B sort | $B uniq -c
echo CPUS-DONE
exec $B poweroff -f
`
	for _, cpus := range testCPUs(1, 2, 4, MaxCPUs) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		var console bytes.Buffer
		err := Run(ctx, Config{Kernel: Bundle, CPUs: cpus, Console: &console, InitFiles: map[string][]byte{
			"init": []byte(script), "probe": amd64Probe,
		}})
		cancel()
		out := strings.ReplaceAll(console.String(), "\r", "")
		for _, want := range []string{fmt.Sprintf("CPUS=%d\n", cpus), "8 " + digest + "\n", "8 x86_64 exit=42\n", "CPUS-DONE"} {
			if err != nil || !strings.Contains(out, want) {
				t.Fatalf("%d CPUs: no %q: %v\n%s", cpus, want, err, out)
			}
		}
	}
}

// Where a process begins on a guest with two CPUs. A command of a shell
// that waits for it begins on the shell's CPU: to begin on the other one
// took a wakeup of that CPU's goroutine, and two of the shell's, for every
// command. A child whose parent goes on running is on the other CPU soon
// after, and not at the next tick.
func TestGuestSpawnPlacement(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	// The CPU of a task is field 39 of its stat, and the 37th after the
	// name, which may have spaces.
	script := `#!/bin/busybox sh
B=/bin/busybox
$B mount -t proc proc /proc
i=0; same=0
while [ $i -lt 20 ]; do
	$B cut -d' ' -f39 /proc/self/stat > /there
	read -r there < /there
	read -r s < /proc/$$/stat; set -- ${s##*) }
	[ "$there" = "${37}" ] && same=$((same+1))
	i=$((i+1))
done
echo SAME=$same
i=0; apart=0
while [ $i -lt 5 ]; do
	(read -r s < /proc/self/stat; set -- ${s##*) }; echo ${37} > /there) &
	j=0; while [ $j -lt 3000 ]; do j=$((j+1)); done
	read -r s < /proc/$$/stat; set -- ${s##*) }
	wait
	read -r there < /there
	[ "$there" != "${37}" ] && apart=$((apart+1))
	i=$((i+1))
done
echo APART=$apart
echo PLACEMENT-DONE
exec $B poweroff -f
`
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var console bytes.Buffer
	err := Run(ctx, Config{Kernel: Bundle, CPUs: 2, Console: &console, InitFiles: map[string][]byte{"init": []byte(script)}})
	out := strings.ReplaceAll(console.String(), "\r", "")
	var same, apart int
	for _, line := range strings.Split(out, "\n") {
		fmt.Sscanf(line, "SAME=%d", &same)
		fmt.Sscanf(line, "APART=%d", &apart)
	}
	if err != nil || !strings.Contains(out, "PLACEMENT-DONE") {
		t.Fatalf("%v\n%s", err, out)
	}
	// Not all of them: the kernel's own threads run on the CPUs too.
	t.Logf("%d of 20 commands began on their shell's CPU, %d of 5 children left a busy parent's", same, apart)
	if same < 15 {
		t.Errorf("%d of 20 commands began on their shell's CPU\n%s", same, out)
	}
	if apart < 3 {
		t.Errorf("%d of 5 children of a parent that went on left its CPU\n%s", apart, out)
	}
}

// A process that a shell starts in a cgroup with the cpuset controller, as
// systemd and container runtimes put their services, may run on every CPU
// of the cpuset, as the shell may. A held task's cpus_ptr is its one CPU,
// and fork gave a child of the same cpuset its parent's cpus_ptr, so the
// child, and all it started, ran on that CPU alone: nproc said 1.
func TestGuestCpusetChildren(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	const cpus = 4
	script := `#!/bin/busybox sh
B=/bin/busybox
$B mount -t proc proc /proc
$B mkdir -p /sys
$B mount -t sysfs sys /sys
$B mount -t cgroup2 none /sys/fs/cgroup
echo +cpuset > /sys/fs/cgroup/cgroup.subtree_control
$B mkdir /sys/fs/cgroup/svc
echo $$ > /sys/fs/cgroup/svc/cgroup.procs
i=0
while [ $i -lt 10 ]; do
	$B sleep 0.01
	echo "CHILD=$($B nproc)"
	i=$((i+1))
done
echo "GRANDCHILD=$($B sh -c "$B nproc")"
echo "SHELL=$($B grep Cpus_allowed_list /proc/$$/status | $B cut -f2)"
echo CPUSET-DONE
exec $B poweroff -f
`
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var console bytes.Buffer
	err := Run(ctx, Config{Kernel: Bundle, CPUs: cpus, Console: &console, InitFiles: map[string][]byte{"init": []byte(script)}})
	out := strings.ReplaceAll(console.String(), "\r", "")
	if err != nil || !strings.Contains(out, "CPUSET-DONE") {
		t.Fatalf("%v\n%s", err, out)
	}
	lines := map[string]int{}
	for line := range strings.SplitSeq(out, "\n") {
		lines[line]++
	}
	if n := lines[fmt.Sprintf("CHILD=%d", cpus)]; n != 10 || lines[fmt.Sprintf("GRANDCHILD=%d", cpus)] != 1 {
		t.Errorf("%d of 10 children in a cpuset had %d CPUs\n%s", n, cpus, out)
	}
	if lines[fmt.Sprintf("SHELL=0-%d", cpus-1)] != 1 {
		t.Errorf("the shell lost CPUs\n%s", out)
	}
}

// A program that begins again and again while another process changes the
// CPUs it may run on (testdata/sched.c), beside programs that keep two of
// the four CPUs busy: with the policy SCHED_FIFO, which gives way to nothing
// where it begins, and without. A kernel that asked a CPU's stopper twice to
// move it left that CPU with nothing but its stopper, and the guest hung
// when the next program was sent there.
func TestGuestSchedStorm(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	rounds, again := 8, 3000
	if raceEnabled {
		rounds, again = 2, 300
	}
	files := map[string][]byte{
		"again": []byte("#!/bin/sh\n[ \"$1\" -gt 0 ] || exit 0\nexec /bin/busybox sh /again $(($1 - 1))\n"),
		"init": []byte(fmt.Sprintf(`#!/bin/busybox sh
B=/bin/busybox
/sched-arm64 pin 1 $B sh -c 'while :; do :; done' & b0=$!
/sched-amd64 pin 2 $B sh -c 'while :; do :; done' & b1=$!
i=0
while [ $i -lt %d ]; do
	a=arm64; [ $((i %% 2)) = 1 ] && a=amd64
	if [ $((i %% 4)) = 3 ]; then $B sh /again %d & else /sched-$a fifo 10 $B sh /again %d & fi
	p=$!
	/sched-$a flip $p 5 a || echo "FAILED flip: $?"
	wait $p || echo "FAILED again: $?"
	for m in 1 2 4 8; do /sched-$a pin $m $B true || echo "FAILED pin $m: $?"; done
	echo ROUND
	i=$((i+1))
done
kill $b0 $b1
echo STORM-DONE
exec $B poweroff -f
`, rounds, again, again)),
	}
	for _, name := range []string{"arm64", "amd64"} {
		elf, err := os.ReadFile("testdata/sched-" + name + ".elf")
		if err != nil {
			t.Fatal(err)
		}
		files["sched-"+name] = elf
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	var console bytes.Buffer
	err := Run(ctx, Config{Kernel: Bundle, CPUs: 4, Console: &console, InitFiles: files})
	out := strings.ReplaceAll(console.String(), "\r", "")
	if err != nil || strings.Count(out, "ROUND\n") != rounds || strings.Contains(out, "FAIL") || !strings.Contains(out, "STORM-DONE") {
		t.Fatalf("%v\n%s", err, out)
	}
}

// A task that is woken on a CPU that another program keeps busy, where it
// was when it went to sleep, leaves for an idle CPU (testdata/sched.c). A
// wakeup names the waker's CPU, which is about to be idle where the waker
// sleeps next. Where the waker goes on instead, the task found that CPU busy
// at every wakeup, and stayed behind the program for good, with two other
// CPUs idle.
func TestGuestWakePlacement(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	if raceEnabled {
		t.Skip("the CPUs take turns")
	}
	const wakes = 60
	files := map[string][]byte{}
	for _, name := range []string{"arm64", "amd64"} {
		elf, err := os.ReadFile("testdata/sched-" + name + ".elf")
		if err != nil {
			t.Fatal(err)
		}
		files["sched-"+name] = elf
	}
	for _, test := range []struct {
		cpus int
		more string
	}{{2, "sleep"}, {4, "sleep"}, {4, "spin"}} {
		files["init"] = []byte(fmt.Sprintf(`#!/bin/busybox sh
B=/bin/busybox
/sched-arm64 pin 1 $B sh -c 'while :; do :; done' &
for a in arm64 amd64; do
	/sched-$a wake %d %x %s
done
echo WAKE-DONE
exec $B poweroff -f
`, wakes, 1<<test.cpus-1, test.more))
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		var console bytes.Buffer
		err := Run(ctx, Config{Kernel: Bundle, CPUs: test.cpus, Console: &console, InitFiles: files})
		cancel()
		out := strings.ReplaceAll(console.String(), "\r", "")
		if err != nil || strings.Count(out, "BEHIND ") != 2 || strings.Contains(out, "FAIL") || !strings.Contains(out, "WAKE-DONE") {
			t.Fatalf("%d CPUs, %s: %v\n%s", test.cpus, test.more, err, out)
		}
		for line := range strings.SplitSeq(out, "\n") {
			var behind, last int
			if n, _ := fmt.Sscanf(line, "BEHIND %d %d", &behind, &last); n != 2 {
				continue
			}
			// Not always at once, and a move back for a while does no harm.
			t.Logf("%d CPUs, a waker that goes on to %s: %d of %d times behind the busy program, %d in the last half", test.cpus, test.more, behind, wakes, last)
			if last > wakes/4 {
				t.Errorf("%d CPUs, a waker that goes on to %s: %d of the last %d times behind the busy program", test.cpus, test.more, last, wakes/2)
			}
		}
	}
}

// A change of the CPUs that a task may run on returns, also if the task was
// on its way to sleep (testdata/sched.c). It waits for the CPU's stopper to
// move a task that was let go of its CPU, and a stopper that found the task
// held there again left the change to the task's next return to user mode:
// the caller waited, not to be killed, for as long as the task slept.
func TestGuestAffinityReturns(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	if raceEnabled {
		t.Skip("the CPUs take turns")
	}
	files := map[string][]byte{"init": []byte(`#!/bin/busybox sh
for i in 1 2 3; do
	for a in arm64 amd64; do /sched-$a doze 500; done
done
echo DOZE-DONE
exec /bin/busybox poweroff -f
`)}
	for _, name := range []string{"arm64", "amd64"} {
		elf, err := os.ReadFile("testdata/sched-" + name + ".elf")
		if err != nil {
			t.Fatal(err)
		}
		files["sched-"+name] = elf
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var console bytes.Buffer
	err := Run(ctx, Config{Kernel: Bundle, CPUs: 4, Console: &console, InitFiles: files})
	out := strings.ReplaceAll(console.String(), "\r", "")
	if err != nil || strings.Count(out, "DOZE ") != 6 || strings.Contains(out, "FAIL") || !strings.Contains(out, "DOZE-DONE") {
		t.Fatalf("%v\n%s", err, out)
	}
	for line := range strings.SplitSeq(out, "\n") {
		var calls, stuck int
		if n, _ := fmt.Sscanf(line, "DOZE %d %d", &calls, &stuck); n != 2 {
			continue
		}
		t.Logf("%d changes, %d of 4 callers stuck", calls, stuck)
		if stuck != 0 {
			t.Errorf("%d of 4 calls of sched_setaffinity() did not return", stuck)
		}
	}
}

// Programs of several threads (testdata/threads.c) on a guest's CPUs: what
// they do with atomic instructions, with locks and with code that one
// thread writes while the others run it comes out as on one CPU.
func TestGuestThreads(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	// How often the code that changes runs: less under the race detector,
	// where the CPUs take turns and nothing of this is at once.
	rounds := 30
	if raceEnabled {
		rounds = 3
	}
	files := map[string][]byte{"init": []byte(`#!/bin/busybox sh
for i in 1 2 3; do
	for p in arm64 arm64-lse amd64; do /threads-$p || echo "FAILED $p: $?"; done
done
/threads-arm64 9 || echo "FAILED 9 threads: $?"
/threads-amd64 9 || echo "FAILED 9 threads: $?"
# Code that changes while other CPUs run it, many times over.
i=0
while [ $i -lt ` + strconv.Itoa(rounds) + ` ]; do
	for p in arm64 amd64; do /threads-$p 4 8 > /out || echo "FAILED code, $p: $(/bin/busybox cat /out)"; done
	i=$((i+1))
done
echo THREADS-DONE
exec /bin/busybox poweroff -f
`)}
	for _, name := range []string{"arm64", "arm64-lse", "amd64"} {
		elf, err := os.ReadFile("testdata/threads-" + name + ".elf")
		if err != nil {
			t.Fatal(err)
		}
		files["threads-"+name] = elf
	}
	for _, cpus := range testCPUs(1, 2, 4, MaxCPUs) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		var console bytes.Buffer
		err := Run(ctx, Config{Kernel: Bundle, Accelerator: testAccelerator, CPUs: cpus, Console: &console, InitFiles: files})
		cancel()
		out := strings.ReplaceAll(console.String(), "\r", "")
		if err != nil || strings.Count(out, "threads ok\n") != 11 || strings.Contains(out, "FAIL") || !strings.Contains(out, "THREADS-DONE") {
			t.Fatalf("%d CPUs: %v\n%s", cpus, err, out)
		}
	}
}

// The litmus tests of testdata/litmus.c, of both architectures, on two and
// four of the guest's CPUs: threads that race on a few places, and no
// outcome that the processor's order forbids, which for x86-64 code on an
// ARM64 host the translator's order keeps from coming out (internal/x64,
// order_arm64.go). ROOMETTE_LITMUS is how many rounds each test runs: more
// for a stress test.
func TestGuestLitmus(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	rounds := 3000
	if raceEnabled {
		rounds = 300
	}
	if n, err := strconv.Atoi(os.Getenv("ROOMETTE_LITMUS")); err == nil && n > 0 {
		rounds = n
	}
	files := map[string][]byte{"init": []byte(`#!/bin/busybox sh
for p in amd64 arm64; do echo "== $p"; /litmus-$p ` + strconv.Itoa(rounds) + ` || echo "FAILED $p: $?"; done
echo LITMUS-DONE
exec /bin/busybox poweroff -f
`)}
	for _, name := range []string{"amd64", "arm64"} {
		elf, err := os.ReadFile("testdata/litmus-" + name + ".elf")
		if err != nil {
			t.Fatal(err)
		}
		files["litmus-"+name] = elf
	}
	for _, cpus := range []int{2, 4} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		var console bytes.Buffer
		err := Run(ctx, Config{Kernel: Bundle, CPUs: cpus, Console: &console, InitFiles: files})
		cancel()
		out := strings.ReplaceAll(console.String(), "\r", "")
		// Each line with what came out that must not have, under the
		// architecture it came out on.
		var bad []string
		arch := ""
		for _, line := range strings.Split(out, "\n") {
			if a, ok := strings.CutPrefix(line, "== "); ok {
				arch = a
				continue
			}
			for _, what := range []string{" forbidden", " torn", " wrong"} {
				if strings.Contains(line, what) && !strings.Contains(line, ": 0"+what) {
					bad = append(bad, arch+": "+line)
				}
			}
		}
		t.Logf("%d CPUs:\n%s", cpus, litmusLines(out))
		if err != nil || strings.Count(out, "litmus ok\n") != 2 || len(bad) > 0 || !strings.Contains(out, "LITMUS-DONE") {
			t.Errorf("%d CPUs, %d rounds a test: outcomes that the order forbids:\n\t%s\n%v\n%s", cpus, rounds, strings.Join(bad, "\n\t"), err, out)
		}
	}
}

// litmusLines are the lines of out that litmus printed.
func litmusLines(out string) string {
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "== ") || strings.Contains(line, " of ") || strings.Contains(line, "torn") || strings.HasPrefix(line, "litmus") {
			lines = append(lines, "\t"+line)
		}
	}
	return strings.Join(lines, "\n")
}

// Programs whose mappings change while their threads run on other CPUs,
// four at once on the guest's CPUs (testdata/spaces.c): no CPU goes on with
// what it knew of an address space that changed, also not one that left
// the address space for another and took it up again (kw_switch_pgd), nor
// with a page table that the kernel freed (CONFIG_PT_RECLAIM).
func TestGuestAddressSpaces(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	args := "4 20000 200 20000" // threads, moves of a page, forks, blocks given back
	if raceEnabled || testAccelerator != nil {
		args = "4 2000 20 2000"
	}
	files := map[string][]byte{"init": []byte(`#!/bin/busybox sh
for p in arm64 amd64 arm64 amd64; do (/spaces-$p ` + args + ` || echo "FAILED $p: $?") & done
wait
echo SPACES-DONE
exec /bin/busybox poweroff -f
`)}
	for _, name := range []string{"arm64", "amd64"} {
		elf, err := os.ReadFile("testdata/spaces-" + name + ".elf")
		if err != nil {
			t.Fatal(err)
		}
		files["spaces-"+name] = elf
	}
	// One CPU runs the address space that a page moves in, and finds
	// nothing that it kept of it changed; more than four take long on a
	// host with four, and catch less.
	for _, cpus := range testCPUs(2, 4) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		var console bytes.Buffer
		err := Run(ctx, Config{Kernel: Bundle, Accelerator: testAccelerator, CPUs: cpus, Console: &console, InitFiles: files})
		cancel()
		out := strings.ReplaceAll(console.String(), "\r", "")
		if err != nil || strings.Count(out, "spaces ok\n") != 4 || strings.Contains(out, "FAIL") || !strings.Contains(out, "SPACES-DONE") {
			t.Fatalf("%d CPUs: %v\n%s", cpus, err, out)
		}
	}
}

// Programs that lose and regain access to their memory while the kernel
// moves it, and one that executes itself with READ_IMPLIES_EXEC
// (testdata/protect.c). No CPU stores into a page's old place once the
// kernel has copied it: a page that mprotect() took the access from, and not
// flushed yet, counted as one that no CPU knows, and what a thread stored
// before the flush was lost.
func TestGuestProtect(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	args := "4 20 8192 128" // threads, rounds, pages, pages that each thread stores into
	if raceEnabled || testAccelerator != nil {
		args = "4 4 8192 128"
	}
	files := map[string][]byte{"init": []byte(`#!/bin/busybox sh
/bin/busybox mount -t proc proc /proc
for p in arm64 amd64; do /protect-$p exec; /protect-$p stores ` + args + `; done
echo PROTECT-DONE
exec /bin/busybox poweroff -f
`)}
	for _, name := range []string{"arm64", "amd64"} {
		elf, err := os.ReadFile("testdata/protect-" + name + ".elf")
		if err != nil {
			t.Fatal(err)
		}
		files["protect-"+name] = elf
	}
	for _, cpus := range testCPUs(4) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		var console bytes.Buffer
		err := Run(ctx, Config{Kernel: Bundle, Accelerator: testAccelerator, CPUs: cpus, Memory: 512 << 20, Console: &console, InitFiles: files})
		cancel()
		out := strings.ReplaceAll(console.String(), "\r", "")
		if err != nil || strings.Count(out, "exec OK\n") != 2 || strings.Count(out, "stores OK\n") != 2 || strings.Contains(out, "FAIL") || !strings.Contains(out, "PROTECT-DONE") {
			t.Fatalf("%d CPUs: %v\n%s", cpus, err, out)
		}
	}
}

// Cancel while every CPU of the guest is busy: with programs that never
// call the kernel, with ones that do nothing else, and with ones that
// sleep.
func TestCancelGuestCPUs(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	script := []byte(`#!/bin/busybox sh
B=/bin/busybox
$B mount -t devtmpfs dev /dev
$B sleep 300 &
while :; do :; done &
while :; do :; done &
while :; do $B true; done &
while :; do $B head -c 65536 /dev/zero | $B cat > /dev/null; done &
echo READY-TO-CANCEL
while :; do :; done
`)
	for i := range 3 {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		r, w := io.Pipe()
		done := make(chan error, 1)
		go func() {
			err := Run(ctx, Config{Kernel: Bundle, Accelerator: testAccelerator, CPUs: testCPUs(4)[0], Console: w, InitFiles: map[string][]byte{"init": script}})
			w.Close()
			done <- err
		}()
		scanner := bufio.NewScanner(r)
		ready := false
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), "READY-TO-CANCEL") {
				ready = true
				// Each time at another moment of what the CPUs do.
				time.Sleep(time.Duration(i) * 37 * time.Millisecond)
				cancel()
			}
		}
		err := <-done
		r.Close()
		cancel()
		if !ready || !errors.Is(err, context.Canceled) {
			t.Fatalf("guest cancellation: ready=%t, error=%v", ready, err)
		}
	}
}

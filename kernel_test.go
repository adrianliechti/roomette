package roomette

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/internal/kernel"
)

// The embedded kernels must route guest instructions to the host CPU,
// address their memory with as many bits as they are for, and share it
// between several CPUs or not.
func TestBundleUsesHostCPU(t *testing.T) {
	for _, b := range []struct {
		name   string
		kernel []byte
		limit  uint64
		shared bool
	}{{"Bundle", Bundle, MaxMemory, true}, {"Bundle32", Bundle32, Max32Memory, false}} {
		mod, err := kernel.Decode(b.kernel)
		if err != nil {
			t.Fatal(b.name, err)
		}
		for _, name := range []string{"cpu_run", "cpu_x64_run"} {
			if !slices.ContainsFunc(mod.Imports, func(i kernel.Import) bool {
				return i.Module == "roomette" && i.Name == name && i.Kind == kernel.KindFunc
			}) {
				t.Fatalf("%s: missing guest CPU import %s", b.name, name)
			}
		}
		if arches, err := Section(b.kernel, "roomette.guest_arches"); err != nil || string(arches) != "arm64 amd64" {
			t.Fatalf("%s: guest architectures %q: %v", b.name, arches, err)
		}
		if _, ok := mod.Exports["kw_debug_run_ref"]; ok {
			t.Fatalf("%s contains the upstream reference interpreter", b.name)
		}
		if got := mod.MaxMemory(); got != b.limit {
			t.Fatalf("%s reaches %d MiB of memory, not %d", b.name, got>>20, b.limit>>20)
		}
		if len(mod.Mems) != 1 || mod.Mems[0].Shared != b.shared {
			t.Fatalf("%s: a memory that is shared between CPUs: %t", b.name, !b.shared)
		}
	}
}

//go:embed testdata/amd64.elf
var amd64Probe []byte

func TestAMD64Guest(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	// The AMD64 probe exercises fork/COW, wait4, signal/XMM restore and uname. Its ARM64
	// parent then runs its own uname in the same kernel.
	script := "#!/bin/busybox sh\n/probe\necho \" exit=$?\"\n/bin/busybox uname -m\nexec /bin/busybox poweroff -f\n"
	var console bytes.Buffer
	err := Run(ctx, Config{Kernel: Bundle, Accelerator: testAccelerator, Console: &console, InitFiles: map[string][]byte{
		"init": []byte(script), "probe": amd64Probe,
	}})
	out := strings.ReplaceAll(console.String(), "\r", "")
	if err != nil || !strings.Contains(out, "x86_64 exit=42\naarch64\n") {
		t.Fatalf("mixed architecture guest: %v\n%s", err, out)
	}
}

// A program that dies of a fault which nothing handles leaves a line in the
// kernel's log that names the address, its registers and the file and offset
// of the instruction: an arm64 program's with pc, sp and lr, an x86-64
// program's with ip, sp and the page fault's error code, each from its own
// registers, and also for an address at or above TASK_SIZE
// (testdata/segv-*.S).
func TestGuestFaultLog(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	files := map[string][]byte{"init": []byte(`#!/bin/busybox sh
/segv-arm64; /segv-arm64 high; /segv-amd64; /segv-amd64 high
/bin/busybox dmesg | /bin/busybox grep 'segv-a[rm][md]64\['
echo FAULTS-DONE
exec /bin/busybox poweroff -f
`)}
	for _, name := range []string{"arm64", "amd64"} {
		elf, err := os.ReadFile("testdata/segv-" + name + ".elf")
		if err != nil {
			t.Fatal(err)
		}
		files["segv-"+name] = elf
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var console bytes.Buffer
	err := Run(ctx, Config{Kernel: Bundle, Accelerator: testAccelerator, Console: &console, InitFiles: files})
	out := strings.ReplaceAll(console.String(), "\r", "")
	if err != nil || !strings.Contains(out, "FAULTS-DONE") {
		t.Fatalf("%v\n%s", err, out)
	}
	const (
		arm64 = ` pc [0-9a-f]+ in segv-arm64\[[0-9a-f]+,[0-9a-f]+\+[0-9a-f]+\] sp ffff[0-9a-f]{8} lr 0 \(read\)`
		amd64 = ` ip 0{10}[0-9a-f]{6} sp 00007ff[0-9a-f]{9} error 4 in segv-amd64\[[0-9a-f]+,[0-9a-f]+\+[0-9a-f]+\]`
	)
	for _, line := range []string{
		`segv-arm64\[\d+\]: segfault at 40` + arm64,
		`segv-arm64\[\d+\]: fault above TASK_SIZE at 1000000000000` + arm64,
		`segv-amd64\[\d+\]: segfault at 40` + amd64,
		`segv-amd64\[\d+\]: fault above TASK_SIZE at 7ffffffff800` + amd64,
	} {
		if !regexp.MustCompile(line).MatchString(out) {
			t.Errorf("no line %s\n%s", line, out)
		}
	}
}

// A seccomp filter sees an x86-64 program's system calls with x86-64's
// AUDIT_ARCH and numbers, also those that it allows without running, from
// the table of system calls that it always allows (testdata/seccomp.c). That
// table was arm64's for both, so a filter of an arm64 program that killed
// the system calls of every other architecture let an x86-64 program that it
// ran make any: x86-64's mount, 165, was arm64's getrusage.
func TestGuestSeccompArch(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	files := map[string][]byte{"probe": amd64Probe, "init": []byte(`#!/bin/busybox sh
B=/bin/busybox
/seccomp-arm64 aarch64 $B true; echo "arm64 under arm64: $?"
/seccomp-arm64 aarch64 /probe; echo "amd64 under arm64: $?"
/seccomp-amd64 x86_64 /probe; echo " amd64 under amd64: $?"
/seccomp-amd64 x86_64 $B true; echo "arm64 under amd64: $?"
echo SECCOMP-DONE
exec $B poweroff -f
`)}
	for _, name := range []string{"arm64", "amd64"} {
		elf, err := os.ReadFile("testdata/seccomp-" + name + ".elf")
		if err != nil {
			t.Fatal(err)
		}
		files["seccomp-"+name] = elf
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var console bytes.Buffer
	err := Run(ctx, Config{Kernel: Bundle, Accelerator: testAccelerator, Console: &console, InitFiles: files})
	out := strings.ReplaceAll(console.String(), "\r", "")
	if err != nil || !strings.Contains(out, "SECCOMP-DONE") {
		t.Fatalf("%v\n%s", err, out)
	}
	// 159 is a death by SIGSYS, SECCOMP_RET_KILL_PROCESS's.
	for _, want := range []string{"arm64 under arm64: 0\n", "amd64 under arm64: 159\n", "x86_64 amd64 under amd64: 42\n", "arm64 under amd64: 159\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q\n%s", want, out)
		}
	}
}

// What a debugger and a program that handles its own faults and system
// calls see (testdata/debug.c): a breakpoint in the vDSO, which a tracer
// writes into the tracee's copy of the page and the tracee then hits; an
// arm64 tracer's syscall stops, which x7 tells apart; the address of an
// arm64 alignment fault in SIGBUS and in the signal frame; the frame of a
// signal that no fault raised; and syscall user dispatch, whose handler
// returns through the vDSO's sigreturn.
func TestGuestDebug(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	files := map[string][]byte{"init": []byte(`#!/bin/busybox sh
for m in vdso x7 align fault sud; do out=$(/debug-arm64 $m 2>&1); echo "arm64 $m: $out ($?)"; done
for m in vdso fault sud; do out=$(/debug-amd64 $m 2>&1); echo "amd64 $m: $out ($?)"; done
echo DEBUG-DONE
exec /bin/busybox poweroff -f
`)}
	for _, name := range []string{"arm64", "amd64"} {
		elf, err := os.ReadFile("testdata/debug-" + name + ".elf")
		if err != nil {
			t.Fatal(err)
		}
		files["debug-"+name] = elf
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var console bytes.Buffer
	err := Run(ctx, Config{Kernel: Bundle, Accelerator: testAccelerator, Console: &console, InitFiles: files})
	out := strings.ReplaceAll(console.String(), "\r", "")
	if err != nil || !strings.Contains(out, "DEBUG-DONE") {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"arm64 vdso: vdso ok (0)", "arm64 x7: x7 ok (0)", "arm64 align: align ok (0)",
		"arm64 fault: fault ok (0)", "arm64 sud: sud ok (0)", "amd64 vdso: vdso ok (0)", "amd64 fault: fault ok (0)",
		"amd64 sud: sud ok (0)"} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("no %q\n%s", want, out)
		}
	}
}

func TestKernelPoweroff(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	var console bytes.Buffer
	// Timmy supplies its distro init in the boot layer. The kernel's initramfs
	// unpacker needs the parent directory to exist when it installs that file.
	files := map[string][]byte{
		"init":                            []byte("#!/bin/busybox sh\n/kw/layer/usr/local/sbin/kw-init\nexec /bin/busybox poweroff -f\n"),
		"kw/layer/usr/local/sbin/kw-init": []byte("#!/bin/busybox sh\necho GO-GUEST-READY\n"),
	}
	err := Run(ctx, Config{Kernel: Bundle, Console: &console, InitFiles: files})
	if err != nil || !strings.Contains(console.String(), "GO-GUEST-READY") {
		t.Fatalf("boot: %v\n%s", err, console.String())
	}
}

// The guest has the memory that Config.Memory asks for, from the least to
// the most that its kernel reaches, and Run refuses a size that it cannot
// give.
// A kernel that panics ends the run with an error, and says why on the
// console: here its init exits.
func TestKernelPanic(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var output bytes.Buffer
	err := Run(ctx, Config{Kernel: Bundle, Console: &output, InitFiles: map[string][]byte{"init": []byte("#!/bin/busybox sh\nexit 3\n")}})
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != ExitPanic || ctx.Err() != nil {
		t.Fatalf("a panic ended the run with %v\n%s", err, output.String())
	}
	if !strings.Contains(output.String(), "Attempted to kill init") {
		t.Fatalf("the console does not say why:\n%s", output.String())
	}
	// A guest that halts or restarts says so with its error too.
	for command, code := range map[string]int{"halt": ExitHalt, "reboot": ExitRestart} {
		err := Run(ctx, Config{Kernel: Bundle, InitFiles: map[string][]byte{"init": []byte("#!/bin/busybox sh\nexec /bin/busybox " + command + " -f\n")}})
		if !errors.As(err, &exit) || exit.Code != code {
			t.Errorf("%s -f ended the run with %v, want code %d", command, err, code)
		}
	}
}

func TestGuestMemory(t *testing.T) {
	for _, size := range []int64{-1, MinMemory - 64<<10, MaxMemory + 64<<10, 100<<20 + 4096} {
		if err := Run(t.Context(), Config{Kernel: Bundle, Memory: size}); err == nil {
			t.Errorf("memory of %d bytes: no error", size)
		}
	}
	if err := Run(t.Context(), Config{Kernel: Bundle32, Memory: Max32Memory + 64<<10}); err == nil {
		t.Error("a kernel with 32-bit addresses and more than 4 GiB: no error")
	}
	if testing.Short() {
		t.Skip("guest boot")
	}
	const script = "#!/bin/busybox sh\n/bin/busybox mount -t proc proc /proc\n/bin/busybox grep MemTotal /proc/meminfo\nexec /bin/busybox poweroff -f\n"
	// The most memory takes 2 GiB of the host's, for the kernel's record
	// of its pages. Windows counts all of a guest's memory as taken from
	// the start, and has less to give than the most.
	most := int64(MaxMemory)
	if runtime.GOOS == "windows" {
		most = 16 << 30
	}
	for _, c := range []struct {
		kernel []byte
		size   int64
	}{{Bundle, MinMemory}, {Bundle, Max32Memory}, {Bundle, Max32Memory + 64<<10}, {Bundle, most}, {Bundle32, MinMemory}, {Bundle32, Max32Memory}} {
		size := c.size
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		var console bytes.Buffer
		err := Run(ctx, Config{Kernel: c.kernel, Memory: size, Console: &console, InitFiles: map[string][]byte{"init": []byte(script)}})
		cancel()
		var kb int64
		if _, after, ok := strings.Cut(console.String(), "MemTotal:"); ok {
			fmt.Sscan(after, &kb)
		}
		// The kernel keeps its image and a page structure per page.
		if err != nil || kb<<10 > size || kb<<10 < size-size/16-16<<20 {
			t.Fatalf("memory of %d MiB: MemTotal %d kB: %v\n%s", size>>20, kb, err, console.String())
		}
	}
}

// A guest with more than 4 GiB uses what is above them: it fills 5 GiB of
// its 6 with random bytes, half of them a copy of the other half, and
// compares the halves. The test takes that much of the host's memory, so
// it runs only when ROOMETTE_FILL_MEMORY=1 asks for it.
func TestGuestMemoryAbove4GiB(t *testing.T) {
	if os.Getenv("ROOMETTE_FILL_MEMORY") != "1" {
		t.Skip("set ROOMETTE_FILL_MEMORY=1 to fill 5 GiB of guest memory")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	const script = `#!/bin/busybox sh
B=/bin/busybox
$B mount -t devtmpfs dev /dev
$B mount -t tmpfs -o size=95% tmpfs /mnt
$B dd if=/dev/urandom of=/mnt/a bs=1M count=2560 2>/dev/null && $B cp /mnt/a /mnt/b && $B cmp /mnt/a /mnt/b && $B ls -s /mnt && echo FILL-SAME
exec $B poweroff -f
`
	var console bytes.Buffer
	err := Run(ctx, Config{Kernel: Bundle, Memory: 6 << 30, Console: &console, InitFiles: map[string][]byte{"init": []byte(script)}})
	if err != nil || !strings.Contains(console.String(), "FILL-SAME") {
		t.Fatalf("fill: %v\n%s", err, console.String())
	}
}

// Cancel with several Linux tasks parked inside the same Wasm instance.
func TestCancelGuest(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	r, w := io.Pipe()
	defer r.Close()
	done := make(chan error, 1)
	go func() {
		script := []byte("#!/bin/busybox sh\n/bin/busybox sleep 300 &\n/bin/busybox sleep 300 &\necho READY-TO-CANCEL\nwhile :; do :; done\n")
		err := Run(ctx, Config{Kernel: Bundle, Console: w, InitFiles: map[string][]byte{"init": script}})
		w.Close()
		done <- err
	}()
	scanner := bufio.NewScanner(r)
	ready := false
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), "READY-TO-CANCEL") {
			ready = true
			cancel()
		}
	}
	if err := <-done; !ready || !errors.Is(err, context.Canceled) {
		t.Fatalf("guest cancellation: ready=%t, error=%v", ready, err)
	}
}

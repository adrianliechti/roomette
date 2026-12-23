//go:build (linux && (amd64 || arm64)) || (darwin && arm64)

package roomette

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/accel/hvf"
	"github.com/adrianliechti/roomette/accel/kvm"
	"github.com/adrianliechti/roomette/internal/host"
)

// hypervisor returns the backend for the host's hypervisor, or skips the
// test. On macOS the test needs a signature: see tools/hvf/exec.sh.
func hypervisor(t *testing.T) accel.Backend {
	if testing.Short() {
		t.Skip("guest boot")
	}
	open := kvm.Open
	if runtime.GOOS == "darwin" {
		open = hvf.Open
	}
	memory, err := host.Reserve(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Release(memory)
	if err := host.Commit(memory); err != nil {
		t.Fatal(err)
	}
	vm, err := open(t.Context(), accel.Config{Arch: runtime.GOARCH, CPUs: 1, ABIVersion: accel.ABIVersion, Features: hostISA(), Memory: memory})
	if errors.Is(err, accel.ErrUnavailable) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := vm.Close(); err != nil {
		t.Fatal(err)
	}
	return open
}

// Where the host has a hypervisor, other tests' guests of one CPU run with
// it too: programs of the host's architecture then run on its CPU, and
// those of the other are translated beside them.
//
// The programs run directly throughout, on the side that Roomette chooses,
// and with a change of sides every few runs, without and with the kernel's
// links to translated code in between.
func TestGuestHypervisor(t *testing.T) {
	open := hypervisor(t)
	for _, mode := range []struct {
		name, debug string
		every, link int
	}{{"Direct", "direct=1", 0, switchRuns}, {"Chosen", "", 0, switchRuns}, {"Alternating", "", 3, switchRuns}, {"Linked", "", 5, 2}} {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv("ROOMETTE_ACCEL", "")
			t.Setenv("ROOMETTE_DEBUG", mode.debug)
			testAccelerator, switchEvery, linkAfter = open, mode.every, mode.link
			defer func() { testAccelerator, switchEvery, linkAfter = nil, 0, switchRuns }()
			testHypervisorGuests(t)
		})
	}
}

func testHypervisorGuests(t *testing.T) {
	t.Run("NewCode", testGuestNewCode)
	t.Run("AMD64Guest", TestAMD64Guest)
	t.Run("FaultLog", TestGuestFaultLog)
	t.Run("SeccompArch", TestGuestSeccompArch)
	t.Run("Debug", TestGuestDebug)
	t.Run("AMD64ABI", TestAMD64ABI)
	t.Run("Clock", TestGuestClock)
	t.Run("AddressSpaces", TestGuestAddressSpaces)
	t.Run("Threads", TestGuestThreads)
	t.Run("Cancel", TestCancelGuestCPUs)
}

// Programs see new code, their own and another process's, whichever side
// each of them is on (testdata/newcode).
func testGuestNewCode(t *testing.T) {
	probe := filepath.Join(t.TempDir(), "newcode")
	build := exec.Command("go", "build", "-o", probe, "./testdata/newcode")
	build.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0", "GOFLAGS=")
	if out, err := build.CombinedOutput(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			t.Skip(err)
		}
		t.Fatalf("%v\n%s", err, out)
	}
	elf, err := os.ReadFile(probe)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	var console bytes.Buffer
	const script = `#!/bin/busybox sh
/bin/busybox mkdir -p /tmp /proc
/bin/busybox mount -t proc proc /proc
/bin/busybox mount -t tmpfs tmpfs /tmp
/newcode
exec /bin/busybox poweroff -f
`
	err = Run(ctx, Config{Kernel: Bundle, Accelerator: testAccelerator, Console: &console, InitFiles: map[string][]byte{"init": []byte(script), "newcode": elf}})
	if output := console.String(); err != nil || !strings.Contains(output, "newcode ok") {
		t.Fatalf("%v\n%s", err, output)
	}
}

// Memory that the guest frees goes back to the host while the VM has it
// mapped. Linux and user code still see the same pages when it is used again.
func TestGuestHypervisorMemory(t *testing.T) {
	open := hypervisor(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	var console bytes.Buffer
	const script = `#!/bin/busybox sh
B=/bin/busybox
$B mkdir -p /tmp && $B mount -t tmpfs -o size=300m tmpfs /tmp
want=$($B seq 1 12000000 | $B head -c 80000000 | $B sha256sum)
for i in 1 2 3; do
	$B seq 1 12000000 | $B head -c 80000000 > /tmp/a
	$B cp /tmp/a /tmp/b
	[ "$($B sha256sum < /tmp/a)" = "$want" ] && [ "$($B sha256sum < /tmp/b)" = "$want" ] || echo "round $i differs"
	$B rm /tmp/a /tmp/b
	$B sleep 4
done
echo finished
exec $B poweroff -f
`
	err := Run(ctx, Config{Kernel: Bundle, Accelerator: open, Memory: 512 << 20, Console: &console, InitFiles: map[string][]byte{"init": []byte(script)}})
	if output := console.String(); err != nil || !strings.Contains(output, "finished") || strings.Contains(output, "differs") {
		t.Fatalf("%v\n%s", err, output)
	}
}

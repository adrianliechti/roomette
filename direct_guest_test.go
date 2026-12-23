//go:build linux && (amd64 || arm64)

package roomette

import (
	"os"
	"testing"

	"github.com/adrianliechti/roomette/accel/kvm"
)

// Where the host has KVM, other tests' guests of one CPU run with it too:
// programs of the host's architecture then run on its CPU, and those of the
// other are translated beside them.
func TestGuestKVM(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		t.Skip(err)
	}
	f.Close()
	testAccelerator = kvm.Open
	defer func() { testAccelerator = nil }()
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

//go:build arm64 || amd64

package roomette

import (
	"fmt"

	"github.com/adrianliechti/roomette/internal/virtio"
)

// irqVirtio is the bit in a CPU's word of interrupts for the virtio devices
// (WASM_IRQ_VIRTIO).
const irqVirtio = 1 << 10

// maxDevices is how many virtio-mmio devices the kernel looks for, a
// window of registers each from virtio.Base on (arch/wasm/kernel/virtio.c).
const maxDevices = 32

// virtioDevices is the guest's virtio devices in the order that the kernel
// finds them in: its console, its disks, which it names in that order, its
// network, the balloon through which it gives memory back, the host's
// random numbers, its sockets, then a file system for each share.
func virtioDevices(c Config, disks []*disk, cons *console, bal *balloon) ([]virtio.Device, error) {
	devices := []virtio.Device{cons}
	for _, d := range disks {
		devices = append(devices, d)
	}
	if c.Network != nil {
		devices = append(devices, c.Network.link)
	}
	devices = append(devices, bal, &entropy{})
	if c.Sockets != nil {
		devices = append(devices, c.Sockets.Virtio())
	}
	tags := map[string]bool{}
	for _, s := range c.Shares {
		dev, err := s.device()
		if err != nil {
			return nil, err
		}
		if tags[s.Tag] {
			return nil, fmt.Errorf("roomette: two shares with the tag %q", s.Tag)
		}
		tags[s.Tag] = true
		devices = append(devices, dev)
	}
	if len(devices) > maxDevices {
		return nil, fmt.Errorf("roomette: %d virtio devices: the kernel has room for %d", len(devices), maxDevices)
	}
	return devices, nil
}

// startVirtio gives the machine its virtio devices, of which it always has
// the console, the balloon and the random numbers. interrupt is how a
// goroutine that is none of the kernel's interrupts the CPU of a number for
// them; without it the first CPU finds out where it calls the host.
func (m *machine) startVirtio(devices []virtio.Device, interrupt func(cpu int)) {
	m.vioWake = make(chan struct{}, 1)
	if interrupt == nil {
		interrupt = func(int) {
			select {
			case m.vioWake <- struct{}{}:
			default:
			}
		}
	}
	// The kernel's handler asks each device for its interrupt status,
	// which is where a device does what it woke a CPU for.
	m.vio = virtio.NewBus(m.mem, devices, interrupt)
}

// pollVirtio is for the first CPU where it calls the host: the devices that
// wait for a CPU are served, and the kernel is interrupted for what they
// returned, and for what the host's goroutines held for it.
func (m *machine) pollVirtio() {
	var bits uint32
	if m.vio.Poll() {
		bits = irqVirtio
	}
	if m.held.Load() != 0 {
		bits |= m.held.Swap(0)
	}
	if bits != 0 {
		m.raise(bits)
	}
}

// waiting says whether the first CPU has something to do where it would
// idle: a device that called wake, or an interrupt that was held for it.
func (m *machine) waiting() bool { return m.vio.Waiting() || m.held.Load() != 0 }

// virtio answers one of the imports through which the kernel reads and
// writes the registers of the virtio-mmio devices, for the CPU of a
// number. raise interrupts that CPU.
func (m *machine) virtio(name string, cpu int, raise func()) func(s []uint64) {
	b := m.vio
	switch name {
	case "wasm_mmio_read":
		return func(s []uint64) { s[0] = b.Read(cpu, s[0], int(s[1])) }
	case "wasm_mmio_write":
		return func(s []uint64) {
			// What a device did for a notification ends on this CPU.
			if b.Write(cpu, s[0], int(s[1]), s[2]) {
				raise()
			}
		}
	}
	return nil
}

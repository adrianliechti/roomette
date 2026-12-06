//go:build arm64 || amd64

package roomette

import (
	"fmt"
	"strings"

	"github.com/adrianliechti/roomette/internal/virtio"
)

// irqVirtio is the bit in a CPU's word of interrupts for the virtio devices
// (WASM_IRQ_VIRTIO).
const irqVirtio = 1 << 10

// maxDevices is how many virtio devices the kernel's transport looks for
// (KWVIRTIO_MAX_DEVICES).
const maxDevices = 32

// virtioDevices is the guest's virtio devices in the order that the kernel
// finds them in: its console, which writes to out, its disks, which it
// names in that order, its network, the balloon through which it gives
// memory back, its sockets, then a file system for each share.
func virtioDevices(c Config, disks []*disk, out *consoleOut) ([]virtio.Device, error) {
	devices := []virtio.Device{&console{out: out}}
	for _, d := range disks {
		devices = append(devices, d)
	}
	if c.Network != nil {
		devices = append(devices, c.Network.link)
	}
	devices = append(devices, &balloon{})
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
// the console and the balloon. interrupt is how a goroutine that is none of the kernel's
// interrupts the CPU of a number for them; without it the first CPU finds
// out where it calls the host.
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
// returned.
func (m *machine) pollVirtio() {
	if m.vio.Poll() {
		m.raise(irqVirtio)
	}
}

// virtio answers one of the transport's imports for the CPU of a number.
// raise interrupts that CPU.
func (m *machine) virtio(name string, cpu int, raise func()) func(s []uint64) {
	b := m.vio
	switch strings.TrimPrefix(name, "wasm_driver_virtio_") {
	case "init":
		return func(s []uint64) { s[0] = uint64(uint32(b.Init(s[0]))) }
	case "features":
		return func(s []uint64) { s[0] = b.Features(s[0]) }
	case "set_features":
		return func(s []uint64) { s[0] = uint64(uint32(b.SetFeatures(s[0], s[1]))) }
	case "config":
		return func(s []uint64) { b.Config(s[0], s[1], s[2], s[3], s[4]) }
	case "status":
		return func(s []uint64) { b.Status(s[0], s[1]) }
	case "queue_max":
		return func(s []uint64) { s[0] = uint64(b.QueueMax(s[0], s[1])) }
	case "queue_set":
		return func(s []uint64) { s[0] = uint64(uint32(b.QueueSet(s[0], s[1], s[2], s[3], s[4], s[5]))) }
	case "notify":
		return func(s []uint64) {
			// What the device did for this CPU ends on it.
			if b.Notify(cpu, s[0], s[1]) {
				raise()
			}
		}
	case "interrupt":
		return func(s []uint64) { s[0] = uint64(b.Interrupt(s[0])) }
	}
	return nil
}

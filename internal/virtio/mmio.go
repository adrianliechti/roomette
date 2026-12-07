package virtio

import "encoding/binary"

// Base is the address of the first device's registers (WASM_MMIO_BASE in
// the kernel's asm/io.h), above any guest's memory. Each device has Window
// bytes of them, and the next device's follow.
const (
	Base   = 1 << 40
	Window = 0x200
)

// The registers of virtio-mmio's version 2 (virtio 1.2, 4.2.2), by offset.
const (
	regMagic            = 0x000
	regVersion          = 0x004
	regDeviceID         = 0x008
	regVendorID         = 0x00c
	regDeviceFeatures   = 0x010
	regDeviceFeatSel    = 0x014
	regDriverFeatures   = 0x020
	regDriverFeatSel    = 0x024
	regQueueSel         = 0x030
	regQueueNumMax      = 0x034
	regQueueNum         = 0x038
	regQueueReady       = 0x044
	regQueueNotify      = 0x050
	regInterruptStatus  = 0x060
	regInterruptAck     = 0x064
	regStatus           = 0x070
	regQueueDescLow     = 0x080
	regQueueDescHigh    = 0x084
	regQueueDriverLow   = 0x090
	regQueueDriverHigh  = 0x094
	regQueueDeviceLow   = 0x0a0
	regQueueDeviceHigh  = 0x0a4
	regSHMLenLow        = 0x0b0
	regSHMLenHigh       = 0x0b4
	regConfigGeneration = 0x0fc
	regConfig           = 0x100

	mmioMagic   = 0x74726976 // "virt"
	mmioVersion = 2
	mmioVendor  = 0x45544d52 // "RMTE"
)

// registers is what the driver wrote to a device's registers, which the
// host keeps until it uses it: features a word at a time, a queue's size
// and rings until the driver says that the queue is ready.
type registers struct {
	deviceSel, driverSel uint32
	accepted             uint64
	status               uint8
	queueSel             uint32
	queues               []queueRegisters
}

type queueRegisters struct {
	num                  uint32
	desc, driver, device uint64
	ready                bool
}

// at is the device whose registers have the address, and the offset in
// them; nil where there is no device, whose registers then read as zeros.
func (b *Bus) at(addr uint64) (*slot, uint64) {
	if addr < Base {
		return nil, 0
	}
	i := (addr - Base) / Window
	if i >= uint64(len(b.slots)) {
		return nil, 0
	}
	return b.slots[i], (addr - Base) % Window
}

// features is what the device offers, with the transport's features.
func (s *slot) features() uint64 {
	return s.dev.Features() | featureVersion1 | featureIndirect | featureEventIdx
}

// queue is what the driver wrote of the queue that it selected, or nil if
// the device has no such queue. The caller holds mu.
//
// +checklocks:s.mu
func (s *slot) queue() *queueRegisters {
	r := &s.regs
	if int(r.queueSel) >= len(s.sizes) {
		return nil
	}
	for len(r.queues) < len(s.sizes) {
		r.queues = append(r.queues, queueRegisters{})
	}
	return &r.queues[r.queueSel]
}

// Read is wasm_mmio_read: size bytes of the registers at addr, on the CPU
// of that number. Reading the interrupt status has a device that called
// wake do what it called it for first.
func (b *Bus) Read(cpu int, addr uint64, size int) uint64 {
	s, off := b.at(addr)
	if s == nil {
		return 0
	}
	if off >= regConfig {
		var v [8]byte
		if config := s.dev.Config(); off-regConfig < uint64(len(config)) {
			copy(v[:min(size, len(v))], config[off-regConfig:])
		}
		return binary.LittleEndian.Uint64(v[:])
	}
	switch off {
	case regMagic:
		return mmioMagic
	case regVersion:
		return mmioVersion
	case regDeviceID:
		return uint64(s.dev.ID())
	case regVendorID:
		return mmioVendor
	case regInterruptStatus:
		s.serve()
		// The CPU that asks is the one that is told.
		s.irq.Store(false)
		return uint64(s.pending.Load())
	case regSHMLenLow, regSHMLenHigh:
		return 0xffffffff // no shared memory
	case regConfigGeneration:
		return uint64(s.generation.Load())
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch off {
	case regDeviceFeatures:
		if sel := s.regs.deviceSel; sel < 2 {
			return s.features() >> (32 * sel) & 0xffffffff
		}
	case regQueueNumMax:
		if q := int(s.regs.queueSel); q < len(s.sizes) {
			return uint64(s.sizes[q])
		}
	case regQueueReady:
		if q := int(s.regs.queueSel); q < len(s.regs.queues) && s.regs.queues[q].ready {
			return 1
		}
	case regStatus:
		return uint64(s.regs.status)
	}
	return 0
}

// Write is wasm_mmio_write: size bytes of value to the registers at addr,
// on the CPU of that number. It says whether to interrupt that CPU: a
// device returned buffers. No device has configuration that the driver
// writes.
func (b *Bus) Write(cpu int, addr uint64, size int, value uint64) bool {
	s, off := b.at(addr)
	if s == nil || off >= regConfig {
		return false
	}
	switch off {
	case regQueueNotify:
		return s.notify(cpu, value)
	case regInterruptAck:
		s.pending.And(^uint32(value))
		return false
	}
	v := uint32(value)
	s.mu.Lock()
	defer s.mu.Unlock()
	r := &s.regs
	switch off {
	case regDeviceFeatSel:
		r.deviceSel = v
	case regDriverFeatSel:
		r.driverSel = v
	case regDriverFeatures:
		if r.driverSel < 2 {
			shift := 32 * r.driverSel
			r.accepted = r.accepted&^(0xffffffff<<shift) | uint64(v)<<shift
		}
	case regQueueSel:
		r.queueSel = v
	case regQueueNum, regQueueDescLow, regQueueDescHigh, regQueueDriverLow, regQueueDriverHigh,
		regQueueDeviceLow, regQueueDeviceHigh:
		q := s.queue()
		if q == nil {
			break
		}
		switch off {
		case regQueueNum:
			q.num = v
		case regQueueDescLow, regQueueDescHigh:
			q.desc = half(q.desc, off == regQueueDescHigh, v)
		case regQueueDriverLow, regQueueDriverHigh:
			q.driver = half(q.driver, off == regQueueDriverHigh, v)
		default:
			q.device = half(q.device, off == regQueueDeviceHigh, v)
		}
	case regQueueReady:
		if q := s.queue(); q != nil {
			if v == 0 {
				q.ready = !s.setQueue(int(r.queueSel), 0, 0, 0, 0)
			} else {
				q.ready = s.setQueue(int(r.queueSel), q.num, q.desc, q.driver, q.device)
			}
		}
	case regStatus:
		if v == 0 {
			s.reset()
			break
		}
		status := uint8(v)
		// The driver reads the status back to see whether the device
		// takes the features.
		if status&statusFeaturesOK != 0 && r.status&statusFeaturesOK == 0 &&
			(r.accepted&^s.features() != 0 || r.accepted&featureVersion1 == 0) {
			status &^= statusFeaturesOK
		}
		r.status = status
		// A device works once the driver took features that it has.
		if status&(statusFeaturesOK|statusDriverOK) == statusFeaturesOK|statusDriverOK && !s.live {
			s.start()
		}
	}
	return false
}

// half sets the low or high 32 bits of an address.
func half(addr uint64, high bool, v uint32) uint64 {
	if high {
		return addr&0xffffffff | uint64(v)<<32
	}
	return addr&^0xffffffff | uint64(v)
}

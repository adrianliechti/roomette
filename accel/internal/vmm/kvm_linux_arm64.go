package vmm

import (
	"fmt"
	"math/bits"
	"unsafe"

	"github.com/adrianliechti/roomette/accel"
)

// From Linux's arch/arm64/include/uapi/asm/kvm.h.
const (
	kvmIRQLine            = 0x4008ae61
	kvmGetOneReg          = 0x4010aeab
	kvmSetOneReg          = 0x4010aeac
	kvmARMVCPUInit        = 0x4020aeae
	kvmARMPreferredTarget = 0x8020aeaf
	capabilityAddressSize = 165 // KVM_CAP_ARM_VM_IPA_SIZE

	exitMMIO = 6
)

func checkHost() error { return nil }

// machineType is the size of the VM's physical addresses, which are those
// up to end.
func (v *vm) machineType(end uint64) (uintptr, error) {
	const smallest, usual = 32, 40
	size := uintptr(max(smallest, bits.Len64(end-1)))
	if size <= usual {
		// Hosts know the default without the capability.
		if limit, err := ioctl(v.system, kvmCheckExtension, capabilityAddressSize); err != nil || limit == 0 || limit >= usual {
			return 0, nil
		} else if size <= limit {
			return limit, nil
		}
	} else if limit, err := ioctl(v.system, kvmCheckExtension, capabilityAddressSize); err == nil && size <= limit {
		return size, nil
	}
	return 0, fmt.Errorf("%w: the guest's memory takes addresses of %d bits", accel.ErrUnavailable, size)
}

func (v *vm) setup() error { return nil }

const kvmSystemRegister = 0x6030_0000_0013_0000

func coreRegister(offset uint64) uint64 { return 0x6030_0000_0010_0000 | offset/4 }

func (c *vcpu) setup() error {
	var target struct {
		target   uint32
		features [7]uint32
	}
	if _, err := ioctl(c.vm.fd, kvmARMPreferredTarget, uintptr(unsafe.Pointer(&target))); err != nil {
		return fmt.Errorf("find the CPU's type: %w", err)
	}
	if _, err := ioctl(c.fd, kvmARMVCPUInit, uintptr(unsafe.Pointer(&target))); err != nil {
		return fmt.Errorf("initialize the CPU: %w", err)
	}
	granules := struct {
		id      uint64
		address uintptr
	}{kvmSystemRegister | systemRegister(3, 0, 0, 7, 0), uintptr(unsafe.Pointer(&c.state.scale))} // ID_AA64MMFR0_EL1
	if _, err := ioctl(c.fd, kvmGetOneReg, uintptr(unsafe.Pointer(&granules))); err != nil {
		return fmt.Errorf("read the CPU's features: %w", err)
	}
	if c.state.scale>>28&15 == 15 {
		return fmt.Errorf("%w: the CPU has no 4 KiB pages", accel.ErrUnavailable)
	}
	settings := []systemSetting{
		{coreRegister(31*8 + 3*8), monitorStack},
		{coreRegister(32 * 8), monitorEnter}, // PC
		{coreRegister(33 * 8), monitorFlags},
	}
	for _, s := range c.systemSettings() {
		settings = append(settings, systemSetting{kvmSystemRegister | s.register, s.value})
	}
	for _, s := range settings {
		argument := struct {
			id      uint64
			address uintptr
		}{s.register, uintptr(unsafe.Pointer(&s.value))}
		if _, err := ioctl(c.fd, kvmSetOneReg, uintptr(unsafe.Pointer(&argument))); err != nil {
			return fmt.Errorf("set register %#x: %w", s.register, err)
		}
	}
	c.state.scale = scaleOf(counterFrequency())
	c.newCode = true
	return nil
}

func (c *vcpu) left() bool {
	return c.run.exitReason == exitMMIO && c.run.exit[0] == doorbell && c.state.reason != reasonBroken
}

// An interruption brings the VM an interrupt, which the monitor takes.
type interruption struct{ raised bool }

func (i *interruption) line(c *vcpu, level uint32) error {
	line := struct{ irq, level uint32 }{0, level} // the IRQ pin of CPU 0
	if _, err := ioctl(c.vm.fd, kvmIRQLine, uintptr(unsafe.Pointer(&line))); err != nil {
		return fmt.Errorf("interrupt: %w", err)
	}
	i.raised = level != 0
	return nil
}

// raise needs no care for the monitor, which has interrupts masked.
func (i *interruption) raise(c *vcpu) error {
	if i.raised {
		return nil
	}
	return i.line(c, 1)
}

func (i *interruption) lower(c *vcpu) error {
	if !i.raised {
		return nil
	}
	return i.line(c, 0)
}

// cleanCode writes a page back to where instruction fetches see it, unless
// they see the data cache (CTR_EL0.IDC).
func cleanCode(page []byte) {
	if ctr := cacheType(); ctr>>28&1 == 0 {
		cleanData(unsafe.Pointer(&page[0]), uintptr(len(page)), 4<<(ctr>>16&15))
	}
}

func cacheType() uint64

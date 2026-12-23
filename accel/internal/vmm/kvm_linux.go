//go:build amd64 || arm64

package vmm

import (
	"errors"
	"fmt"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/adrianliechti/roomette/accel"
	"golang.org/x/sys/unix"
)

const hypervisor = "kvm"

type hostVM struct{ system, fd int }

func (v *vm) open() error {
	v.system, v.fd = -1, -1
	system, err := unix.Open("/dev/kvm", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("%w: open /dev/kvm: %w", accel.ErrUnavailable, err)
	}
	v.system = system
	version, err := ioctl(v.system, kvmGetAPIVersion, 0)
	if err != nil || version != 12 {
		return fmt.Errorf("%w: KVM API version %d (%v)", accel.ErrUnavailable, version, err)
	}
	for _, extension := range []struct {
		number uintptr
		name   string
	}{
		{3, "user memory"}, {16, "changes of the host's mappings"}, {136, "immediate exits"},
	} {
		if n, err := ioctl(v.system, kvmCheckExtension, extension.number); err != nil || n == 0 {
			return fmt.Errorf("%w: this KVM lacks %s", accel.ErrUnavailable, extension.name)
		}
	}
	kind, err := v.machineType(v.ramAddr + uint64(len(v.ram)))
	if err != nil {
		return err
	}
	fd, err := ioctl(v.system, kvmCreateVM, kind)
	if err != nil {
		return fmt.Errorf("create a VM: %w", err)
	}
	v.fd = int(fd)

	if err := v.allocate(); err != nil {
		return err
	}
	for slot, region := range []memoryRegion{
		{address: v.ramAddr, size: uint64(len(v.ram)), host: address(v.ram)},
		{address: monitorBase, size: uint64(len(v.memory)), host: address(v.memory)},
	} {
		region.slot = uint32(slot)
		if _, err := ioctl(v.fd, kvmSetUserMemoryRegion, uintptr(unsafe.Pointer(&region))); err != nil {
			return fmt.Errorf("give the VM its memory: %w", err)
		}
	}
	v.fill()
	return v.setup()
}

func (h *hostVM) close() error {
	var err error
	for _, fd := range []int{h.fd, h.system} {
		if fd >= 0 {
			err = errors.Join(err, unix.Close(fd))
		}
	}
	h.system, h.fd = -1, -1
	return err
}

type hostVCPU struct {
	fd              int
	process, thread int
	shared          []byte // of KVM, with run at its start
	run             *runState
}

func (c *vcpu) open() error {
	c.fd, c.thread, c.process = -1, unix.Gettid(), unix.Getpid()
	fd, err := ioctl(c.vm.fd, kvmCreateVCPU, 0)
	if err != nil {
		return fmt.Errorf("create a vCPU: %w", err)
	}
	c.fd = int(fd)
	size, err := ioctl(c.system, kvmGetVCPUMmapSize, 0)
	if err != nil {
		return fmt.Errorf("size of the vCPU's shared memory: %w", err)
	}
	if c.shared, err = unix.Mmap(c.fd, 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED); err != nil {
		return fmt.Errorf("map the vCPU's shared memory: %w", err)
	}
	c.run = (*runState)(unsafe.Pointer(&c.shared[0]))
	return c.setup()
}

// runState is the start of struct kvm_run.
type runState struct {
	// The first byte asks for an exit once the CPU can take an interrupt.
	// The second makes KVM_RUN return at once.
	request       uint32
	_             uint32
	exitReason    uint32
	readyForIRQ   uint8
	interruptFlag uint8
	flags         uint16
	_             [2]uint64
	exit          [4]uint64 // by exitReason
}

const (
	requestWindow = 1 << 0
	requestExit   = 1 << 8
)

// kick has KVM_RUN return. The signal is the one that Go itself interrupts
// threads with, whose handler does nothing for code outside Go.
func (h *hostVCPU) kick() {
	atomic.OrUint32(&h.run.request, requestExit)
	unix.Tgkill(h.process, h.thread, unix.SIGURG)
}

func (h *hostVCPU) close() error {
	var err error
	if h.shared != nil {
		err = unix.Munmap(h.shared)
	}
	if h.fd >= 0 {
		err = errors.Join(err, unix.Close(h.fd))
	}
	h.shared, h.run, h.fd = nil, nil, -1
	return err
}

// enter runs the VM until the monitor leaves it. A signal ends user code
// with an interrupt of the VM, so that the monitor saves its registers.
func (c *vcpu) enter() error {
	var interrupt interruption
	atomic.StoreUint64(&c.state.start, 0)
	for {
		// KVM reads the last exit's reason here, to complete a doorbell.
		_, _, errno := syscall.RawSyscall(syscall.SYS_IOCTL, uintptr(c.fd), kvmRun, 0)
		switch {
		case errno == syscall.EINTR || errno == syscall.EAGAIN:
			atomic.AndUint32(&c.run.request, ^uint32(requestExit))
			if err := interrupt.raise(c); err != nil {
				return err
			}
		case errno != 0:
			return fmt.Errorf("run: %w", errno)
		case c.run.exitReason == exitWindow:
			if err := interrupt.raise(c); err != nil {
				return err
			}
		case c.left():
			return interrupt.lower(c)
		default:
			return fmt.Errorf("unexpected exit %d, %#x", c.run.exitReason, c.run.exit)
		}
	}
}

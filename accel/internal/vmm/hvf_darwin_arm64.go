package vmm

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/adrianliechti/roomette/accel"
	"golang.org/x/sys/unix"
)

const hypervisor = "hvf"

// Hypervisor.framework, called without cgo as internal/host calls libSystem.

//go:cgo_import_dynamic hv_vm_create hv_vm_create "/System/Library/Frameworks/Hypervisor.framework/Versions/A/Hypervisor"
//go:cgo_import_dynamic hv_vm_destroy hv_vm_destroy "/System/Library/Frameworks/Hypervisor.framework/Versions/A/Hypervisor"
//go:cgo_import_dynamic hv_vm_map hv_vm_map "/System/Library/Frameworks/Hypervisor.framework/Versions/A/Hypervisor"
//go:cgo_import_dynamic hv_vcpu_create hv_vcpu_create "/System/Library/Frameworks/Hypervisor.framework/Versions/A/Hypervisor"
//go:cgo_import_dynamic hv_vcpu_destroy hv_vcpu_destroy "/System/Library/Frameworks/Hypervisor.framework/Versions/A/Hypervisor"
//go:cgo_import_dynamic hv_vcpu_run hv_vcpu_run "/System/Library/Frameworks/Hypervisor.framework/Versions/A/Hypervisor"
//go:cgo_import_dynamic hv_vcpus_exit hv_vcpus_exit "/System/Library/Frameworks/Hypervisor.framework/Versions/A/Hypervisor"
//go:cgo_import_dynamic hv_vcpu_get_reg hv_vcpu_get_reg "/System/Library/Frameworks/Hypervisor.framework/Versions/A/Hypervisor"
//go:cgo_import_dynamic hv_vcpu_set_reg hv_vcpu_set_reg "/System/Library/Frameworks/Hypervisor.framework/Versions/A/Hypervisor"
//go:cgo_import_dynamic hv_vcpu_set_sys_reg hv_vcpu_set_sys_reg "/System/Library/Frameworks/Hypervisor.framework/Versions/A/Hypervisor"
//go:cgo_import_dynamic hv_vcpu_set_pending_interrupt hv_vcpu_set_pending_interrupt "/System/Library/Frameworks/Hypervisor.framework/Versions/A/Hypervisor"

// The addresses of trampolines to the functions (hvf_darwin_arm64.s).
var (
	hvVMCreateAddr                uintptr
	hvVMDestroyAddr               uintptr
	hvVMMapAddr                   uintptr
	hvVCPUCreateAddr              uintptr
	hvVCPUDestroyAddr             uintptr
	hvVCPURunAddr                 uintptr
	hvVCPUsExitAddr               uintptr
	hvVCPUGetRegAddr              uintptr
	hvVCPUSetRegAddr              uintptr
	hvVCPUSetSysRegAddr           uintptr
	hvVCPUSetPendingInterruptAddr uintptr
)

// The first tells Go's scheduler that the thread may be away for long: a
// garbage collection does not wait for user code. The other two do not.
//
//go:linkname syscall_syscall syscall.syscall
func syscall_syscall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err unix.Errno)

//go:linkname syscall_rawSyscall syscall.rawSyscall
func syscall_rawSyscall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err unix.Errno)

//go:linkname syscall_rawSyscall6 syscall.rawSyscall6
func syscall_rawSyscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err unix.Errno)

// An hvError is a hv_return_t (hv_error.h) other than HV_SUCCESS.
type hvError uint32

const (
	hvBusy        hvError = 0xfae94002
	hvDenied      hvError = 0xfae94007
	hvUnsupported hvError = 0xfae9400f
)

func (e hvError) Error() string {
	switch e {
	case hvBusy:
		return "this process has a virtual machine already, and macOS allows one"
	case hvDenied:
		return "the program is not signed with the entitlement com.apple.security.hypervisor"
	case hvUnsupported:
		return "this Mac has no hypervisor"
	}
	return fmt.Sprintf("Hypervisor.framework error %#x", uint32(e))
}

func hvResult(r1 uintptr) error {
	if uint32(r1) != 0 {
		return hvError(r1)
	}
	return nil
}

// call is for the functions that return at once. Pointers among the
// arguments must be to memory that does not move: not to a stack.
func call(fn, a1, a2, a3 uintptr) error {
	r1, _, _ := syscall_rawSyscall(fn, a1, a2, a3)
	return hvResult(r1)
}

func checkHost() error { return nil }

type hostVM struct{ created bool }

func (v *vm) open() error {
	// What every Mac offers without a configuration of the VM.
	const addressBits = 36
	if v.ramAddr+uint64(len(v.ram)) > 1<<addressBits {
		return fmt.Errorf("%w: the guest's memory takes addresses of more than %d bits", accel.ErrUnavailable, addressBits)
	}
	if err := call(hvVMCreateAddr, 0, 0, 0); err != nil {
		if errors.Is(err, hvBusy) || errors.Is(err, hvDenied) || errors.Is(err, hvUnsupported) {
			return fmt.Errorf("%w: %w", accel.ErrUnavailable, err)
		}
		return fmt.Errorf("create a VM: %w", err)
	}
	v.created = true
	if err := v.allocate(); err != nil {
		return err
	}
	const readWriteExecute = 7
	for _, region := range []struct {
		memory []byte
		at     uint64
	}{{v.ram, v.ramAddr}, {v.memory, monitorBase}} {
		// The VM keeps these pages, whatever the process maps at their
		// addresses later (accel.Config.Memory).
		r1, _, _ := syscall_rawSyscall6(hvVMMapAddr, address(region.memory), uintptr(region.at), uintptr(len(region.memory)), readWriteExecute, 0, 0)
		if err := hvResult(r1); err != nil {
			return fmt.Errorf("give the VM its memory: %w", err)
		}
	}
	v.fill()
	return nil
}

func (h *hostVM) close() error {
	if !h.created {
		return nil
	}
	h.created = false
	return call(hvVMDestroyAddr, 0, 0, 0)
}

type hostVCPU struct {
	id      uint64
	created bool
	exit    *hvExit
	value   uint64 // of a register that the framework returns
}

// hvExit is hv_vcpu_exit_t.
type hvExit struct {
	reason   uint32
	_        uint32
	syndrome uint64
	virtual  uint64
	physical uint64
}

const (
	exitCanceled  = 0
	exitException = 1

	registerPC   = 31
	registerCPSR = 34
	interruptIRQ = 0
)

func (c *vcpu) open() error {
	// The framework writes both through pointers to c, which is in the heap.
	if err := call(hvVCPUCreateAddr, uintptr(unsafe.Pointer(&c.id)), uintptr(unsafe.Pointer(&c.exit)), 0); err != nil {
		return fmt.Errorf("create a vCPU: %w", err)
	}
	c.created = true
	settings := append(c.systemSettings(), systemSetting{systemRegister(3, 4, 4, 1, 0), monitorStack}) // SP_EL1
	for _, s := range settings {
		if err := call(hvVCPUSetSysRegAddr, uintptr(c.id), uintptr(s.register), uintptr(s.value)); err != nil {
			return fmt.Errorf("set register %#x: %w", s.register, err)
		}
	}
	if err := c.set(registerCPSR, monitorFlags); err != nil {
		return err
	}
	c.state.scale = scaleOf(counterFrequency())
	c.newCode = true
	return nil
}

func (h *hostVCPU) set(register uintptr, value uint64) error {
	if err := call(hvVCPUSetRegAddr, uintptr(h.id), register, uintptr(value)); err != nil {
		return fmt.Errorf("set register %d: %w", register, err)
	}
	return nil
}

func (h *hostVCPU) get(register uintptr) (uint64, error) {
	if err := call(hvVCPUGetRegAddr, uintptr(h.id), register, uintptr(unsafe.Pointer(&h.value))); err != nil {
		return 0, fmt.Errorf("read register %d: %w", register, err)
	}
	return h.value, nil
}

// kick has hv_vcpu_run return, or the next one if none runs.
func (h *hostVCPU) kick() { call(hvVCPUsExitAddr, uintptr(unsafe.Pointer(&h.id)), 1, 0) }

func (h *hostVCPU) close() error {
	if !h.created {
		return nil
	}
	h.created, h.exit = false, nil
	return call(hvVCPUDestroyAddr, uintptr(h.id), 0, 0)
}

// enter runs the VM until the monitor leaves it. A kick ends user code with
// an interrupt of the VM, so that the monitor saves its registers.
func (c *vcpu) enter() error {
	c.state.start = 0
	// The framework leaves the program counter at the store to the doorbell.
	if err := c.set(registerPC, monitorEnter); err != nil {
		return err
	}
	for {
		r1, _, _ := syscall_syscall(hvVCPURunAddr, uintptr(c.id), 0, 0)
		if err := hvResult(r1); err != nil {
			return fmt.Errorf("run: %w", err)
		}
		const classDataAbort = 0x24
		switch exit := c.exit; {
		case exit.reason == exitCanceled:
			// The monitor has interrupts masked and takes it in user code.
			// The framework takes it back when the VM is left.
			if err := call(hvVCPUSetPendingInterruptAddr, uintptr(c.id), interruptIRQ, 1); err != nil {
				return fmt.Errorf("interrupt: %w", err)
			}
		case exit.reason == exitException && exit.syndrome>>26&63 == classDataAbort && exit.physical&^pageMask == doorbell:
			if c.state.reason != reasonBroken {
				return nil
			}
			return fmt.Errorf("the monitor faulted, syndrome %#x, address %#x", c.state.syndrome, c.state.fault)
		default:
			if ok, err := c.reflect(); err != nil {
				return err
			} else if !ok {
				return fmt.Errorf("unexpected exit %d, syndrome %#x, address %#x (%#x)", exit.reason, exit.syndrome, exit.virtual, exit.physical)
			}
		}
	}
}

// reflect hands an instruction of user code that trapped to the hypervisor
// to the monitor, as if it had trapped there: the interpreter runs it.
func (c *vcpu) reflect() (bool, error) {
	const (
		classInstructionAbort = 0x20
		classDataAbort        = 0x24
		modeMask              = 15
		vectorSync            = 0x400 // from user code
	)
	class := c.exit.syndrome >> 26 & 63
	if c.exit.reason != exitException || class == classInstructionAbort || class == classDataAbort {
		return false, nil
	}
	flags, err := c.get(registerCPSR)
	if err != nil || flags&modeMask != 0 {
		return false, err
	}
	pc, err := c.get(registerPC)
	if err != nil {
		return false, err
	}
	for _, s := range []systemSetting{
		{systemRegister(3, 0, 5, 2, 0), c.exit.syndrome}, // ESR_EL1
		{systemRegister(3, 0, 4, 0, 1), pc},              // ELR_EL1
		{systemRegister(3, 0, 4, 0, 0), flags},           // SPSR_EL1
	} {
		if err := call(hvVCPUSetSysRegAddr, uintptr(c.id), uintptr(s.register), uintptr(s.value)); err != nil {
			return false, fmt.Errorf("set register %#x: %w", s.register, err)
		}
	}
	return true, errors.Join(c.set(registerCPSR, monitorFlags), c.set(registerPC, monitorVA+codePage*pageSize+vectorSync))
}

// cleanCode writes a page back to where instruction fetches see it. macOS
// does not let programs read the size of a cache line (CTR_EL0). Apple's
// processors have none shorter than this.
func cleanCode(page []byte) {
	const line = 64
	cleanData(unsafe.Pointer(&page[0]), uintptr(len(page)), line)
}

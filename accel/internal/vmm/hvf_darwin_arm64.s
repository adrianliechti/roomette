#include "textflag.h"

TEXT hv_vm_create_trampoline<>(SB),NOSPLIT,$0-0
	JMP	hv_vm_create(SB)
GLOBL	·hvVMCreateAddr(SB), RODATA, $8
DATA	·hvVMCreateAddr(SB)/8, $hv_vm_create_trampoline<>(SB)

TEXT hv_vm_destroy_trampoline<>(SB),NOSPLIT,$0-0
	JMP	hv_vm_destroy(SB)
GLOBL	·hvVMDestroyAddr(SB), RODATA, $8
DATA	·hvVMDestroyAddr(SB)/8, $hv_vm_destroy_trampoline<>(SB)

TEXT hv_vm_map_trampoline<>(SB),NOSPLIT,$0-0
	JMP	hv_vm_map(SB)
GLOBL	·hvVMMapAddr(SB), RODATA, $8
DATA	·hvVMMapAddr(SB)/8, $hv_vm_map_trampoline<>(SB)

TEXT hv_vcpu_create_trampoline<>(SB),NOSPLIT,$0-0
	JMP	hv_vcpu_create(SB)
GLOBL	·hvVCPUCreateAddr(SB), RODATA, $8
DATA	·hvVCPUCreateAddr(SB)/8, $hv_vcpu_create_trampoline<>(SB)

TEXT hv_vcpu_destroy_trampoline<>(SB),NOSPLIT,$0-0
	JMP	hv_vcpu_destroy(SB)
GLOBL	·hvVCPUDestroyAddr(SB), RODATA, $8
DATA	·hvVCPUDestroyAddr(SB)/8, $hv_vcpu_destroy_trampoline<>(SB)

TEXT hv_vcpu_run_trampoline<>(SB),NOSPLIT,$0-0
	JMP	hv_vcpu_run(SB)
GLOBL	·hvVCPURunAddr(SB), RODATA, $8
DATA	·hvVCPURunAddr(SB)/8, $hv_vcpu_run_trampoline<>(SB)

TEXT hv_vcpus_exit_trampoline<>(SB),NOSPLIT,$0-0
	JMP	hv_vcpus_exit(SB)
GLOBL	·hvVCPUsExitAddr(SB), RODATA, $8
DATA	·hvVCPUsExitAddr(SB)/8, $hv_vcpus_exit_trampoline<>(SB)

TEXT hv_vcpu_get_reg_trampoline<>(SB),NOSPLIT,$0-0
	JMP	hv_vcpu_get_reg(SB)
GLOBL	·hvVCPUGetRegAddr(SB), RODATA, $8
DATA	·hvVCPUGetRegAddr(SB)/8, $hv_vcpu_get_reg_trampoline<>(SB)

TEXT hv_vcpu_set_reg_trampoline<>(SB),NOSPLIT,$0-0
	JMP	hv_vcpu_set_reg(SB)
GLOBL	·hvVCPUSetRegAddr(SB), RODATA, $8
DATA	·hvVCPUSetRegAddr(SB)/8, $hv_vcpu_set_reg_trampoline<>(SB)

TEXT hv_vcpu_set_sys_reg_trampoline<>(SB),NOSPLIT,$0-0
	JMP	hv_vcpu_set_sys_reg(SB)
GLOBL	·hvVCPUSetSysRegAddr(SB), RODATA, $8
DATA	·hvVCPUSetSysRegAddr(SB)/8, $hv_vcpu_set_sys_reg_trampoline<>(SB)

TEXT hv_vcpu_set_pending_interrupt_trampoline<>(SB),NOSPLIT,$0-0
	JMP	hv_vcpu_set_pending_interrupt(SB)
GLOBL	·hvVCPUSetPendingInterruptAddr(SB), RODATA, $8
DATA	·hvVCPUSetPendingInterruptAddr(SB)/8, $hv_vcpu_set_pending_interrupt_trampoline<>(SB)

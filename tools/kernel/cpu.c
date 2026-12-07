/* SPDX-License-Identifier: GPL-2.0-or-later */
/* arch/wasm owns the register frames and Sv48 page tables. The Go host
 * executes user instructions and owns the translation caches and monitor. */
#include "kw_emu.h"
#include <stddef.h>

/* Stop the build if the Linux register frame or CPU ABI changes. */
_Static_assert(KW_ABI_VERSION == 7 && sizeof(struct kw_regs) == 848 &&
               offsetof(struct kw_regs, pc) == 256 &&
               offsetof(struct kw_regs, pstate) == 276 &&
               offsetof(struct kw_regs, v) == 288 &&
               offsetof(struct kw_regs, p) == 800 &&
               offsetof(struct kw_regs, ffr) == 832 &&
               offsetof(struct kw_cpu, ev) == 40 &&
               sizeof(struct kw_cpu) <= KW_CPU_SIZE, "incompatible host CPU ABI");
_Static_assert(offsetof(struct kw_x64_regs, rip) == 128 &&
               offsetof(struct kw_x64_regs, fs_base) == 152 &&
               offsetof(struct kw_x64_regs, mxcsr) == 284 &&
               offsetof(struct kw_x64_regs, zmm) == 448 &&
               offsetof(struct kw_x64_regs, k) == 2496 &&
               sizeof(struct kw_x64_regs) == 2624, "incompatible x86 frame");

/* The kernel's linker script ends the initial stack at __start_init_stack +
 * THREAD_SIZE (INIT_TASK_DATA), and wasm-ld defines a symbol of the script
 * only if an object refers to it. Nothing in the kernel does. */
extern char __start_init_stack[];
__attribute__((used)) static char *const init_stack_start = __start_init_stack;

#define IMPORT(name) __attribute__((import_module("roomette"), import_name(#name)))
IMPORT(cpu_run) uint32_t cpu_run(struct kw_cpu *, struct kw_regs *);
IMPORT(cpu_flush) void cpu_flush(struct kw_cpu *, uint64_t, uint64_t);
IMPORT(cpu_clear) void cpu_clear(struct kw_cpu *);
IMPORT(cpu_set_isa) uint64_t cpu_set_isa(struct kw_cpu *, uint64_t);
IMPORT(cpu_x64_run) uint32_t cpu_x64_run(struct kw_cpu *, struct kw_x64_regs *);
IMPORT(cpu_x64_isa_supported) uint64_t cpu_x64_isa_supported(void);
IMPORT(cpu_x64_set_isa) uint64_t cpu_x64_set_isa(struct kw_cpu *, uint64_t);
IMPORT(cpu_x64_load_segment) uint64_t cpu_x64_load_segment(struct kw_x64_regs *,
                                                            uint32_t, uint32_t);

/* Every KW_ISA_* bit kw_emu.h defines. The Go CPU's SetISA keeps those it
 * runs, so kw_cpu_init learns kw_isa_supported() from its answer. */
#define ISA_DEFINED                                                           \
	(KW_ISA_AES | KW_ISA_PMULL | KW_ISA_SHA1 | KW_ISA_SHA2 | KW_ISA_CRC32 |  \
	 KW_ISA_LSE | KW_ISA_SHA512 | KW_ISA_SHA3 | KW_ISA_RDM | KW_ISA_FP16 |   \
	 KW_ISA_DOTPROD | KW_ISA_FHM | KW_ISA_JSCVT | KW_ISA_FCMA |               \
	 KW_ISA_LRCPC | KW_ISA_LRCPC2 | KW_ISA_DPB | KW_ISA_DPB2 | KW_ISA_FLAGM | \
	 KW_ISA_FLAGM2 | KW_ISA_FRINTTS | KW_ISA_LSE2 | KW_ISA_DIT | KW_ISA_SB |  \
	 KW_ISA_PAUTH | KW_ISA_BF16 | KW_ISA_AFP | KW_ISA_SVE)
static uint64_t isa_supported;

void kw_cpu_init(struct kw_cpu *cpu)
{
	*cpu = (struct kw_cpu){0};
	kw_host_reset(cpu);
	isa_supported = cpu_set_isa(cpu, ISA_DEFINED);
}

uint32_t kw_abi_version(void) { return KW_ABI_VERSION; }
uint64_t kw_isa_supported(void) { return isa_supported; }
uint64_t kw_set_isa(struct kw_cpu *cpu, uint64_t isa)
{
	return cpu_set_isa(cpu, isa & ISA_DEFINED);
}
uint32_t kw_run(struct kw_cpu *cpu, struct kw_regs *regs)
{
	return cpu_run(cpu, regs);
}
void kw_clear_reservation(struct kw_cpu *cpu) { cpu_clear(cpu); }
uint32_t kw_x64_run(struct kw_cpu *cpu, struct kw_x64_regs *regs)
{
	return cpu_x64_run(cpu, regs);
}
uint64_t kw_x64_isa_supported(void) { return cpu_x64_isa_supported(); }
uint64_t kw_x64_set_isa(struct kw_cpu *cpu, uint64_t isa)
{
	return cpu_x64_set_isa(cpu, isa & kw_x64_isa_supported());
}
uint64_t kw_x64_load_segment(struct kw_x64_regs *regs, uint32_t seg, uint32_t sel)
{
	return cpu_x64_load_segment(regs, seg, sel);
}
void kw_x64_complete_entropy(struct kw_cpu *cpu, struct kw_x64_regs *regs,
                             uint64_t value, uint32_t success)
{
	unsigned dst = cpu->ev.insn & 15, size = (cpu->ev.insn >> 8) & 255;
	uint64_t result = success ? value : 0;
	if (size == 16)
		result = (regs->gpr[dst] & ~0xffffULL) | (result & 0xffff);
	if (size == 32)
		result = (uint32_t)result;
	regs->gpr[dst] = result;
	regs->rflags = (regs->rflags & ~0x8d5ULL) | !!success;
}
/* cpu_flush(cpu, 0, 0) is of every page table; any other range, of
 * cpu->pgd's alone, and one of all addresses of all of it. */
void kw_flush_tlb_all(struct kw_cpu *cpu) { cpu_flush(cpu, 0, 0); }
void kw_flush_tlb_mm(struct kw_cpu *cpu) { cpu_flush(cpu, 0, ~0ULL); }
void kw_flush_tlb_range(struct kw_cpu *cpu, uint64_t start, uint64_t end)
{
	cpu_flush(cpu, start, end);
}
void kw_set_pgd(struct kw_cpu *cpu, uint64_t pgd)
{
	cpu->pgd = pgd;
	kw_host_reset(cpu);
}
void kw_switch_pgd(struct kw_cpu *cpu, uint64_t pgd, int keep)
{
	cpu->pgd = pgd;
	kw_clear_reservation(cpu);
	if (!keep)
		kw_flush_tlb_mm(cpu);
}
void kw_host_reset(struct kw_cpu *cpu)
{
	kw_clear_reservation(cpu);
	kw_flush_tlb_all(cpu);
}
uint32_t kw_debug_last_stop(struct kw_cpu *cpu, uint64_t *block)
{
	(void)cpu;
	*block = 0;
	return 0;
}

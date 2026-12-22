/* SPDX-License-Identifier: GPL-2.0-or-later */
/*
 * Roomette's Linux/Go CPU ABI. Linux owns the register frames and Sv48
 * page tables in linear memory. The Go host owns its TLB, exclusive
 * monitor and translated code outside that memory.
 */
#ifndef KW_EMU_H
#define KW_EMU_H

#ifdef __KERNEL__
#include <linux/types.h>
#else
#include <stdint.h>
#endif

#ifdef __cplusplus
extern "C" {
#endif

#define KW_ABI_VERSION 7

/*
 * A64 register state of one task. Fixed layout (offsets in bytes): x[0..30]
 * at 0, sp 248, pc 256, nzcv 264, fpcr 268, fpsr 272, pstate 276,
 * tpidr_el0 280, the 32 128-bit V registers at 288 (16-byte aligned;
 * each is two little-endian 64-bit halves, low half first, i.e. the memory
 * image of a little-endian __uint128_t), SVE's P0..P15 at 800 and FFR at
 * 832. Register number 31 is SP or XZR depending on the instruction, as in
 * the architecture; there is no x[31]. With KW_ISA_SVE the Z registers are
 * the V registers, and a predicate has a bit for each byte of one, the
 * lowest for byte 0: v, p and ffr are laid out as SVE's registers are in
 * a signal frame (SVE_SIG_REGS_OFFSET on) and in NT_ARM_SVE.
 */
struct kw_regs {
	uint64_t x[31];
	uint64_t sp;       /* SP_EL0 */
	uint64_t pc;
	uint32_t nzcv;     /* PSTATE.{N,Z,C,V} in bits 31..28 (as MRS NZCV
			      reads them); the other bits are zero */
	uint32_t fpcr;     /* FPCR as MSR/MRS see it */
	uint32_t fpsr;     /* FPSR (cumulative exception flags, QC) */
	uint32_t pstate;   /* the other PSTATE bits EL0 changes, where
			      SPSR_EL1 and MRS keep them: DIT in bit 24
			      (KW_ISA_DIT); the other bits are zero */
	uint64_t tpidr_el0;
	uint64_t v[32][2] __attribute__((aligned(16)));
	uint16_t p[16];
	uint16_t ffr;
} __attribute__((aligned(16)));

enum kw_event_kind {
	KW_EV_BUDGET = 0,      /* instruction budget used up (timer tick point) */
	KW_EV_SYSCALL = 1,     /* SVC #imm (any imm); pc already past it; the
				  number is in x8, the arguments in x0..x5 */
	KW_EV_FAULT = 2,       /* page fault; pc at the faulting instruction */
	KW_EV_ILLEGAL = 3,     /* unallocated or unimplemented encoding, UDF,
				  HLT, HVC, SMC, a system register EL0 may not
				  access; pc at it, ev.insn = the raw word */
	KW_EV_BREAKPOINT = 4,  /* BRK #imm; pc at it, ev.insn = the raw word */
	KW_EV_MISALIGNED = 5,  /* pc not 4-byte aligned (ev.addr = pc), or an
				  exclusive or acquire/release access that is
				  not naturally aligned (ev.addr = the
				  address); pc at the instruction */
	KW_EV_INTERRUPT = 6,   /* *cpu->irq_pending became non-zero */
	KW_EV_FPE = 7,
	KW_EV_GPF = 8,
	KW_EV_ENTROPY = 9,
};

enum kw_access {
	KW_ACCESS_READ = 0,
	KW_ACCESS_WRITE = 1,
	KW_ACCESS_EXEC = 2,
};

struct kw_event {
	uint32_t kind;    /* enum kw_event_kind */
	uint32_t access;  /* enum kw_access, for KW_EV_FAULT */
	uint64_t addr;    /* faulting guest virtual address (FAULT: any byte of
			     the faulting page; MISALIGNED: the address;
			     ILLEGAL/BREAKPOINT: the pc) */
	uint64_t insn;    /* raw instruction, for KW_EV_ILLEGAL and
			     KW_EV_BREAKPOINT */
};

/* Linux reserves an aligned block for the fields below. */
#define KW_CPU_SIZE 128

struct kw_cpu {
	uint64_t phys_base;            /* linear address of physical address 0 */
	uint64_t pgd;                  /* physical address of the root table */
	const volatile uint32_t *irq_pending; /* polled at least every 64
						 instructions; may be NULL */
	uint64_t budget;               /* instructions kw_run may execute */
	uint64_t icount;               /* total instructions executed (stats) */
	struct kw_event ev;            /* details of the last event */
	/* Reserved by the Linux port for SMP. */
	uint32_t jit_busy;
	uint32_t flush_all;
};

/* Zero and initialise the whole KW_CPU_SIZE block. */
void kw_cpu_init(struct kw_cpu *cpu);

/*
 * Run guest code from regs until an event. Returns enum kw_event_kind and
 * fills cpu->ev. Never blocks, never re-enters the kernel.
 * cpu->budget is decremented per retired instruction (SVC retires;
 * faulting/illegal instructions do not) and cpu->icount advanced by the
 * same amount; KW_EV_BUDGET when it reaches exactly 0 (returns at once if
 * 0 on entry). *irq_pending is checked on entry and at the end of every
 * decoded block, which is at least every 64 instructions and at every
 * taken branch out of a block (a branch the decoder followed
 * inside a page is not a check point). Every event leaves regs (incl. pc)
 * exactly at an instruction boundary. Data accesses may be unaligned
 * (SCTLR_EL1.A = 0); SP alignment is not checked.
 */
uint32_t kw_run(struct kw_cpu *cpu, struct kw_regs *regs);

/*
 * The host keeps what it knows of the user memory of the page table at
 * cpu->pgd (its TLB, the code it found there), and may keep it for other
 * page tables as well, to take up again when cpu->pgd names one again. A
 * flush of a range, or of a whole address space, is of cpu->pgd's alone.
 * The host keeps only translations that allowed an access when the walk
 * found them, never an absent or narrower one, so a PTE that only gains
 * access needs no flush.
 */

/* Switch address space: sets cpu->pgd, drops the TLB of every page table
 * and the exclusive monitor. */
void kw_set_pgd(struct kw_cpu *cpu, uint64_t pgd);

/*
 * Switch address space: sets cpu->pgd and clears the exclusive monitor.
 * With keep, what the host kept of the page table at pgd is good but for
 * what the kernel changed in it since this CPU last had it loaded, which it
 * flushes next, before user code runs (kw_flush_tlb_range()). Without, the
 * host drops it. What it keeps of other page tables stays.
 * A host that keeps one page table's at a time drops it when cpu->pgd
 * changes, whatever keep says.
 */
void kw_switch_pgd(struct kw_cpu *cpu, uint64_t pgd, int keep);

void kw_flush_tlb_all(struct kw_cpu *cpu);	/* of every page table */
void kw_flush_tlb_mm(struct kw_cpu *cpu);	/* all of cpu->pgd's */
void kw_flush_tlb_range(struct kw_cpu *cpu, uint64_t start, uint64_t end);

/*
 * Clear the exclusive monitor (LDXR/STXR; call on every context switch /
 * trap return, as exception entry and return clear it on hardware).
 */
void kw_clear_reservation(struct kw_cpu *cpu);

uint32_t kw_abi_version(void);

/*
 * Optional ISA features beyond ARMv8.0-A with FP and AdvSIMD, one bit each
 * (they map to the AT_HWCAP and AT_HWCAP2 bits the kernel reports). Bits
 * 24, 25, 28, 29 and 31..63 are reserved. An instruction of a feature that
 * is not implemented, or not enabled, raises KW_EV_ILLEGAL like any other
 * unknown encoding, and the ID registers MRS reads describe the enabled
 * set. A feature that needs another is only enabled together with it: the
 * kernel never asks for it alone, and kw_set_isa may drop it.
 * kw_isa_supported() says which ones this build implements.
 */
#define KW_ISA_AES	(1ULL << 0)	/* AESE, AESD, AESMC, AESIMC (HWCAP_AES) */
#define KW_ISA_PMULL	(1ULL << 1)	/* PMULL/PMULL2 with 64-bit elements (HWCAP_PMULL);
					   needs KW_ISA_AES */
#define KW_ISA_SHA1	(1ULL << 2)	/* SHA1C, SHA1P, SHA1M, SHA1H, SHA1SU0/1 (HWCAP_SHA1) */
#define KW_ISA_SHA2	(1ULL << 3)	/* SHA256H, SHA256H2, SHA256SU0/1 (HWCAP_SHA2) */
#define KW_ISA_CRC32	(1ULL << 4)	/* CRC32B/H/W/X, CRC32CB/H/W/X (HWCAP_CRC32) */
#define KW_ISA_LSE	(1ULL << 5)	/* LSE atomics: CAS, CASP, SWP, LDADD, LDCLR,
					   LDEOR, LDSET, LD{S,U}{MAX,MIN} (HWCAP_ATOMICS) */
#define KW_ISA_SHA512	(1ULL << 6)	/* SHA512H, SHA512H2, SHA512SU0/1 (HWCAP_SHA512);
					   needs KW_ISA_SHA2: kw_set_isa drops it without */
#define KW_ISA_SHA3	(1ULL << 7)	/* EOR3, BCAX, RAX1, XAR (HWCAP_SHA3) */
#define KW_ISA_RDM	(1ULL << 8)	/* SQRDMLAH, SQRDMLSH (HWCAP_ASIMDRDM) */
#define KW_ISA_FP16	(1ULL << 9)	/* half-precision FP and AdvSIMD arithmetic,
					   FPCR.FZ16 (HWCAP_FPHP, HWCAP_ASIMDHP) */
#define KW_ISA_DOTPROD	(1ULL << 10)	/* SDOT, UDOT (HWCAP_ASIMDDP) */
#define KW_ISA_FHM	(1ULL << 11)	/* FMLAL, FMLAL2, FMLSL, FMLSL2 (HWCAP_ASIMDFHM);
					   needs KW_ISA_FP16 */
#define KW_ISA_JSCVT	(1ULL << 12)	/* FJCVTZS (HWCAP_JSCVT) */
#define KW_ISA_FCMA	(1ULL << 13)	/* FCMLA, FCADD (HWCAP_FCMA) */
#define KW_ISA_LRCPC	(1ULL << 14)	/* LDAPR, LDAPRB, LDAPRH (HWCAP_LRCPC) */
#define KW_ISA_LRCPC2	(1ULL << 15)	/* LDAPUR*, STLUR* (HWCAP_ILRCPC);
					   needs KW_ISA_LRCPC */
#define KW_ISA_DPB	(1ULL << 16)	/* DC CVAP (HWCAP_DCPOP) */
#define KW_ISA_DPB2	(1ULL << 17)	/* DC CVADP (HWCAP2_DCPODP); needs KW_ISA_DPB */
#define KW_ISA_FLAGM	(1ULL << 18)	/* CFINV, RMIF, SETF8, SETF16 (HWCAP_FLAGM) */
#define KW_ISA_FLAGM2	(1ULL << 19)	/* AXFLAG, XAFLAG (HWCAP2_FLAGM2);
					   needs KW_ISA_FLAGM */
#define KW_ISA_FRINTTS	(1ULL << 20)	/* FRINT32Z, FRINT32X, FRINT64Z, FRINT64X
					   (HWCAP2_FRINT) */
#define KW_ISA_LSE2	(1ULL << 21)	/* single-copy atomicity of aligned 16-byte
					   LDP/STP and of unaligned accesses within
					   16 bytes (HWCAP_USCAT) */
#define KW_ISA_DIT	(1ULL << 22)	/* PSTATE.DIT: MSR/MRS DIT, kept in struct
					   kw_regs pstate (HWCAP_DIT) */
#define KW_ISA_SB	(1ULL << 23)	/* SB (HWCAP_SB) */
/* Bit 24 (SSBS) and bit 25 (BTI) are reserved. */
#define KW_ISA_PAUTH	(1ULL << 26)	/* PAC*, AUT*, XPAC*, PACGA, BRA*, BLRA*,
					   RETA*, LDRA* and the hint-space forms, with
					   an IMPLEMENTATION DEFINED algorithm whose
					   PAC is 0, and no keys (HWCAP_PACA, HWCAP_PACG) */
#define KW_ISA_BF16	(1ULL << 27)	/* BFCVT, BFCVTN/N2, BFDOT, BFMLALB/T, BFMMLA
					   (HWCAP2_BF16) */
/* Bit 28 (I8MM) and bit 29 (ECV) are reserved. */
#define KW_ISA_AFP	(1ULL << 30)	/* FPCR.FIZ, AH and NEP: alternate FP behaviour
					   (HWCAP2_AFP) */
#define KW_ISA_SVE	(1ULL << 31)	/* SVE with 128-bit vectors, its P0..P15 and
					   FFR in struct kw_regs (HWCAP_SVE), and
					   with KW_ISA_BF16 its BF16 forms
					   (HWCAP2_SVEBF16); needs KW_ISA_FP16 */
/* Bits 32..63 are reserved. */

/* The KW_ISA_* features the host CPU implements. */
uint64_t kw_isa_supported(void);

/*
 * Enable the features in `isa` that are implemented (isa &
 * kw_isa_supported()) and disable all others; returns the enabled set.
 * kw_cpu_init enables every implemented feature. Call it once at boot,
 * after kw_cpu_init and before the first kw_run. The kernel advertises
 * exactly the returned set to user space (AT_HWCAP, AT_HWCAP2).
 */
uint64_t kw_set_isa(struct kw_cpu *cpu, uint64_t isa);

/*
 * The host changed under a live struct kw_cpu: the kernel's memory was
 * restored into a new module instance (a snapshot). Drop everything that
 * belongs to the old instance (compiled code, if a JIT is built in) and
 * all decoded code. Call it before the first kw_run on the new instance.
 */
void kw_host_reset(struct kw_cpu *cpu);

/* x86 register and event ABI from unkernel PR #100. */
struct kw_x64_st {
	uint64_t sig;
	uint16_t exp;
	uint16_t _pad[3];
};

struct kw_x64_regs {
	uint64_t gpr[16];
	uint64_t rip;
	uint64_t rflags;
	uint64_t orig_rax;
	uint64_t fs_base;
	uint64_t gs_base;
	uint16_t cs;
	uint16_t ss;
	uint16_t ds;
	uint16_t es;
	uint16_t fs;
	uint16_t gs;
	uint32_t is_compat;
	uint32_t tls_base[3];
	uint32_t tls_limit[3];
	uint32_t tls_flags[3];
	/* Hidden segment caches: bases ES/CS/SS/DS; limits/rights ES..GS. */
	uint32_t seg_base[4];
	uint32_t seg_limit[6];
	uint32_t seg_attr[6];
	uint32_t mxcsr;
	uint64_t xcr0;
	uint16_t fpu_cw;
	uint16_t fpu_sw;
	uint16_t fpu_tw;
	uint16_t fpu_fop;
	uint64_t fpu_rip;
	uint64_t fpu_rdp;
	struct kw_x64_st st[8];
	/* ZMM0-31; XMMn and YMMn are the low 16 and 32 bytes of ZMMn. */
	uint64_t zmm[32][8] __attribute__((aligned(64)));
	/* The opmask registers k0-k7 of AVX-512. */
	uint64_t k[8];
	/* MOV/POP SS and LSS inhibit interrupts/debug traps until the next instruction. */
	uint64_t interrupt_shadow;
	uint64_t _debug_pad[7];
} __attribute__((aligned(64)));

/* x86 KW_EV_SYSCALL: ev.insn is how it was entered. */
#define KW_SYSCALL_64       0
#define KW_SYSCALL_INT80    1
#define KW_SYSCALL_SYSENTER 2
#define KW_SYSCALL_COMPAT   3

#define KW_FPE_INTDIV 1
#define KW_FPE_INTOVF 2
#define KW_FPE_FLT    3
/* Floating-point event.insn[31:0] uses Linux FPE_FLT* codes 3 through 8.
 * Bits 39:32 select #MF=16 or #XM=19 (zero keeps the legacy #XM default). */

/* KW_EV_ENTROPY retires RDRAND/RDSEED and advances RIP. Before running the
 * CPU again, obtain a fresh cryptographic random u64 and complete the event.
 * On entropy-source failure pass success=0; the instruction returns CF=0 and
 * a zero destination. The emulator retains no pseudo-random generator state.
 */

/* GPF also carries other protection exceptions: insn[39:32] is the
 * vector (zero means #GP=13), insn[31:0] the error code. Bit 63 marks a
 * retired trap (e.g. INTO); otherwise RIP remains on the faulting instruction.
 * BREAKPOINT is a retired INT1/INT3: RIP points after all prefixes and
 * the instruction; insn is its opcode (F1, CC or CD). */

uint32_t kw_x64_run(struct kw_cpu *cpu, struct kw_x64_regs *regs);
void kw_x64_complete_entropy(struct kw_cpu *cpu, struct kw_x64_regs *regs,
			     uint64_t value, uint32_t success);
/* Load ES=0, CS=1, SS=2, DS=3, FS=4 or GS=5; return 0 or vector/error. */
uint64_t kw_x64_load_segment(struct kw_x64_regs *regs, uint32_t segment, uint32_t selector);

#define KW_X64_ISA_SSE3      (1ULL << 0)
#define KW_X64_ISA_PCLMULQDQ (1ULL << 1)
#define KW_X64_ISA_SSSE3     (1ULL << 2)
#define KW_X64_ISA_FMA       (1ULL << 3)
#define KW_X64_ISA_CX16      (1ULL << 4)
#define KW_X64_ISA_SSE4_1    (1ULL << 5)
#define KW_X64_ISA_SSE4_2    (1ULL << 6)
#define KW_X64_ISA_MOVBE     (1ULL << 7)
#define KW_X64_ISA_POPCNT    (1ULL << 8)
#define KW_X64_ISA_AES       (1ULL << 9)
#define KW_X64_ISA_XSAVE     (1ULL << 10)
#define KW_X64_ISA_AVX       (1ULL << 11)
#define KW_X64_ISA_F16C      (1ULL << 12)
#define KW_X64_ISA_RDRAND    (1ULL << 13)
#define KW_X64_ISA_BMI1      (1ULL << 14)
#define KW_X64_ISA_AVX2      (1ULL << 15)
#define KW_X64_ISA_BMI2      (1ULL << 16)
#define KW_X64_ISA_RDSEED    (1ULL << 17)
#define KW_X64_ISA_SHA       (1ULL << 18)
#define KW_X64_ISA_LZCNT     (1ULL << 19)
#define KW_X64_ISA_LAHF_LM   (1ULL << 20)
#define KW_X64_ISA_XSAVEOPT  (1ULL << 21)
#define KW_X64_ISA_XSAVEC    (1ULL << 22)
#define KW_X64_ISA_FSGSBASE  (1ULL << 23)
#define KW_X64_ISA_IA32      (1ULL << 24)
#define KW_X64_ISA_AVX512F   (1ULL << 25)
#define KW_X64_ISA_AVX512DQ  (1ULL << 26)
#define KW_X64_ISA_AVX512CD  (1ULL << 27)
#define KW_X64_ISA_AVX512BW  (1ULL << 28)
#define KW_X64_ISA_AVX512VL  (1ULL << 29)

/* The KW_X64_ISA_* features this build implements (0: no x86 front end),
 * and their enabled set, as kw_isa_supported() and kw_set_isa() for A64. */
uint64_t kw_x64_isa_supported(void);
uint64_t kw_x64_set_isa(struct kw_cpu *cpu, uint64_t isa);

#ifdef __cplusplus
}
#endif

#endif /* KW_EMU_H */

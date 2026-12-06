# CPU level programs

`TestCPULevels` boots a guest that runs three static programs and compares what they print with what real hardware printed. Each line is a hash over one feature area, so a difference names the area. The third program, for SVE, which the test offers the guest with `ROOMETTE_A64_SVE=1`, has no hardware's record: it checks itself and prints "ok" for each area, or its first difference.

| Program | Built for | Reference (`*.out`) recorded on |
| --- | --- | --- |
| `v3.c` | x86-64-v3: AVX, AVX2, FMA, F16C, BMI1/2, LZCNT, MOVBE, XSAVE/XSAVEC, glibc's AVX2 string functions | An AMD EPYC (Zen 4), Linux |
| `arm.c` | AArch64 with FP16, FHM, BF16, DotProd, RDM, FCMA, JSCVT, FRINT32/64, FlagM/FlagM2, LRCPC/LRCPC2 and LSE2's alignment rule, DIT, SB, pointer authentication (pac-ret, including the non-hint RETAA) | An Apple M4, Linux in Docker Desktop's VM |
| `sve.c` | AArch64 with SVE (128-bit vectors) and its BF16 forms: what SVE computes, against scalar and AdvSIMD instructions and the loops that GCC does not vectorize, FPSR's flags included, under three FPCR settings; and Linux's interface to SVE: AT_HWCAP, `/proc/cpuinfo`, the ID registers, `PR_SVE_SET_VL`, the signal frame's SVE record, `NT_ARM_SVE`, a syscall's zeroing of P0..P15 and FFR, first faults | None: `sve.out` is the program's own "ok" for each area |

The programs compare only what every implementation of the level has in common: no total XSAVE sizes or init tracking, no RCPPS approximations, no PAC values or failed authentication (which traps with FPAC and gives a poisoned pointer without it).

Build them in an Ubuntu 24.04 arm64 container with `gcc`, `gcc-x86-64-linux-gnu` and `libc6-dev-amd64-cross`:

```sh
x86_64-linux-gnu-gcc -O3 -march=x86-64-v3 -mxsave -mxsavec -static -s -o v3.elf v3.c -lm
gcc -O3 -march=armv8.5-a+fp16+fp16fml+bf16 -mbranch-protection=pac-ret -static -s -o arm.elf arm.c -lm
gcc -O2 -fno-tree-vectorize -march=armv8.3-a+sve+bf16 -static -s -o sve.elf sve.c -lm
gzip -9 v3.elf arm.elf sve.elf
```

`sve.elf` vectorizes only its loops that are to be compared with the same loops without SVE. It mounts nothing: the test's init mounts `/proc` for it.

Record a reference by running the program on matching hardware: `./v3.elf > v3.out` on an x86-64 processor with AVX2, FMA and F16C, and `./arm.elf > arm.out` on an ARM64 Linux whose `/proc/cpuinfo` lists the features above. QEMU 8.2 is not a reference: its LDAPURSH with a negative offset loads the wrong bytes.

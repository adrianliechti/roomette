# The Linux patches

Linux 7.3.8 with the 31 patches of [`series`](series), which the build applies in that order with `git am`. This page says what each one does, why Roomette needs it and what could take its place, and then what the port itself consists of. The scripts and the helper that run in the guest, and the build's own files, are in [the build's README](../../README.md).

Eighteen patches are the port and Roomette's changes to it; thirteen touch the rest of the kernel. Outside `arch/wasm` the series adds one file, `mm/vmalloc-flat.c`, and 531 lines to 22 files that Linux has.

## Patches

### The build

| Patch | Lines | What it does | Why Roomette needs it | What could take its place |
| --- | --- | --- | --- | --- |
| `NOMERGE: kbuild: Provide Wasm support in mk_elfconfig` | +20 | Lets `modpost` take Wasm objects. | Kbuild runs `modpost` in every build and expects ELF. | Nothing, until Kbuild knows Wasm. |
| `wasm: allow building with stock LLVM` | +15 | Leaves out section flags that LLVM's Wasm assembler refuses (`export.h`, the initramfs). | The build would need a patched assembler: LLVM 23.1.8's still refuses the `"a"` flag and `.previous`. | A patch to LLVM, beside the three linker patches that the build has already. |
| `wasm: emit built-in module information as a custom section` | +12 | Puts the `.modinfo` records in a custom section of the Wasm module. | Linux extracts `.modinfo` with `objcopy`, which finds no such section in Wasm. | Nothing. |

### Memory

| Patch | Lines | What it does | Why Roomette needs it | What could take its place |
| --- | --- | --- | --- | --- |
| `mm: add VMALLOC_FLAT` | +334 | `vmalloc` returns memory that is contiguous and mapped already. | The kernel's memory is one linear memory, which it cannot remap. | Nothing. A kernel without an MMU would take `fork` and `mmap` from its programs. |
| `mm: allow percpu-km on SMP with a flat vmalloc` | +4 | The per-CPU areas are one contiguous block. | The usual allocator maps scattered pages. | Nothing, with several CPUs. |
| `fuse: limit readdir replies to one page with flat vmalloc` | +7, −2 | A directory read takes one page at a time: the next continues where the last ended. | FUSE maps the pages of the buffer with `vm_map_ram`, which a flat vmalloc does only for pages that follow each other, and the page allocator gives scattered ones on several CPUs. | A buffer of pages that follow each other: 32 lines, which a Roomette patch had for a while, and no faster (listing 50,000 files of a share takes 9 ms either way). Or the host's `max_pages` at 1, with no patch, which makes every FUSE request one page: reading a large file takes three and a half times as long. |

### Tasks and CPUs

| Patch | Lines | What it does | Why Roomette needs it | What could take its place |
| --- | --- | --- | --- | --- |
| `sched: let an arch hold tasks on their CPU except where they can restart` | +295 | A task stays on the CPU that it started on, except at points where its stack may be dropped. | A task's kernel stack is a stack of one thread of the host. | In the Go host alone: a runtime that continues a kernel stack on any thread. Large, and not tried. |
| `kthread, workqueue: restart points for ARCH_TASKS_STAY_ON_CPU` | +105 | Marks where a kernel thread may start again on another CPU. | The other half of the patch above: per-CPU threads would stay on the wrong CPU. | The same. |
| `smp: let an arch wait for a csd and wake its waiter` | +9 | The sender of a call to another CPU sleeps for the answer instead of spinning. | A guest CPU is a thread that the host may not be running. | Without it, spinning on a host with fewer processors than the guest has CPUs. |
| `sched: let an arch poll its pending interrupts in cond_resched()` | +9 | Long loops in the kernel take the timer's tick. | Nothing interrupts Wasm code: a loop that waits for a tick would never end. | Checks for interrupts that the kernel's compiler puts at the end of every loop, which every loop would pay for. |

### x86-64 programs

| Patch | Lines | What it does | Why Roomette needs it | What could take its place |
| --- | --- | --- | --- | --- |
| `eventpoll: pack the events of arch/wasm's x86-64 tasks` | +18 | Writes `epoll_event` in 12 bytes for an x86-64 task. | x86-64 packs the structure, arm64 does not. | Only x86-64 programs outside the kernel, as below. |
| `seccomp: let an arch pick a task's strict-mode syscalls` | +4 | Strict mode has x86-64's numbers for an x86-64 task. | The system calls have other numbers in the two ABIs. | The same. |
| `open, proc: openat2 and fdinfo of arch/wasm's x86-64 tasks` | +32, −9 | `openat2` takes the open flags of `struct open_how` in x86-64's numbers from an x86-64 task, which had no `openat2` (`ENOSYS`), and `/proc/PID/fdinfo` shows such a reader the flags in them, as `fcntl(F_GETFL)` does. | x86-64 numbers `O_DIRECT`, `O_LARGEFILE`, `O_DIRECTORY` and `O_NOFOLLOW` otherwise than arm64, and the arch's table translates arguments in registers only. | `ENOSYS` for `openat2`, which C libraries fall back from, and arm64's numbers in `fdinfo`. |

### The port

| Patch | Lines | What it does | Why Roomette needs it | What could take its place |
| --- | --- | --- | --- | --- |
| `wasm: add the Wasm (WebAssembly) architecture` | +10679, 106 files | The architecture: entry, traps, signals, ptrace, page tables, time, several CPUs, the console. Upstream's, unchanged. | Linux has no port to Wasm. | Nothing. |
| `wasm: run x86-64 user space beside arm64` | +2740 | The x86-64 system calls, signal frames, registers and FPU state, chosen for each program at `exec`. | Programs and images for amd64. | An emulator in user space through `binfmt_misc`: without this patch and the two above, and without the host's translator, so several times slower. |
| `wasm: no flush for a PTE that only gains access` | +27, −55 | Leaves out a call to the host for each page fault. | Speed: the host has nothing to drop for such a page. | Without it, a host call more for every fault. |
| `wasm: let the host keep the translations of recent address spaces` | +198 | The host keeps what it knows of seven address spaces besides the one that runs. | Speed: a switch between processes drops nothing. | Without it, a flush for every switch. |
| `wasm: no snapshots, profiler or host-requested sync` | −1921 | Takes `park.c`, `prof.c` and `sync.c` out of the port, with the interrupts of drivers that are gone. | Neither of Roomette's hosts uses them, and the snapshots needed three patches outside the port. | Leaving them in, with those three patches (park points for every kernel thread, `drop_caches()` for the kernel, a reseed of the random numbers). |
| `wasm: tell the host of a panic from a panic notifier` | +20, −19 | The port registers a panic notifier, the last of the chain, which flushes the console and ends the machine with the message. | The host learns of a panic and why. | The hook in `panic()` that the port had, a patch to `kernel/panic.c`. |
| `wasm: the console is virtio-console` | +49, −341 | Takes the port's console driver (`hvc_wasm`), standard input with its polling in the idle loop, the console's interrupt and its window size out of the port. What stays is a boot console on WASI's standard output, until `hvc0` registers. | The stock virtio-console driver is the console: `hvc0`, with input and a window size. | `hvc_wasm`, a driver of the port's own in `drivers/tty/hvc`, as before. |
| `wasm: the host's devices are virtio-mmio devices` | +117, −4 | The accessors of I/O memory (`readl()` and the rest) call the host for an address from `WASM_MMIO_BASE` (1 TiB) on, above any guest's memory, and a platform device "virtio-mmio" for each of the host's devices there. Their interrupt takes the edge flow, on whichever CPU the host raises it. | The stock virtio-mmio driver is the transport of every device. | `kwvirtio`, a transport of the port's own in `drivers/virtio` with nine imports, 515 lines with the patch that let every CPU call it. |
| `wasm: build with LLVM 23` | +6, −1 | Defines the port's hook for the return to user mode (`arch_exit_to_user_mode_schedule()`) as a static inline function, as the other architectures do. | Clang 23 refuses the macro that named a function of the port's: a static declaration of a function with an external one. | LLVM 22. |
| `wasm: arm64 tasks have SVE` | +286, −48 | SVE with vectors of 16 bytes when the host offers it (`KW_ISA_SVE`): `sve` and `svebf16` in `AT_HWCAP`, `AT_HWCAP2` and `/proc/cpuinfo`, P0 to P15 and FFR in `struct kw_regs`, zero after a system call, an SVE record in signal frames that `rt_sigreturn` takes back, `PR_SVE_SET_VL` and `PR_SVE_GET_VL`, and `NT_ARM_SVE` for `ptrace`, all in arm64's formats. | Programs built for SVE, and glibc's SVE functions. | Nothing: without it SVE is an illegal instruction. |
| `wasm: x86-64 tasks have AVX-512 state` | +299, −131 | An x86-64 task has ZMM0-31 and the opmask registers, and XCR0 enables their state where the host offers AVX-512. Signal frames and `NT_X86_XSTATE` hold the XSAVE image in the standard format with its components; `/proc/cpuinfo` lists the five extensions. `sigreturn` refuses a frame that XRSTOR would, `AT_MINSIGSTKSZ` is what a frame takes of an alternate stack at most, and `sigaltstack` takes x86-64's least stack of 2048 bytes from an x86-64 task; a frame that would leave the alternate stack is not written. | x86-64-v4 programs, on hosts with AVX-512 or with `ROOMETTE_X64_LEVEL=v4`. | The 16 YMM registers alone, and no x86-64-v4. |
| `wasm: a vDSO for every task that reads the clock` | +669, −204, 20 files | Every task has a vDSO of its ISA, built by the kernel's own clang and lld: `__kernel_clock_gettime`, `__kernel_gettimeofday` and `__kernel_clock_getres` for arm64 at `LINUX_2.6.39`, the `__vdso_` functions with `time` and `getcpu` for x86-64 at `LINUX_2.6`, and the trampoline of signal handlers that have no `SA_RESTORER` of their own, which a page of its own held before. They read the generic vDSO's data pages, which the timekeeping code fills, and the counter of the clocksource, the host's monotonic nanoseconds, which `CNTVCT_EL0` and `RDTSC` read; a time namespace's clocks and the ones that the vDSO has no answer for are system calls. | Reading the clock is a system call without it, and programs read it all the time: Go's scheduler, JVMs, databases. `clock_gettime` takes about 85 ns, a third of the system call's time. | The stub that the x86-64 frame had, which made the system call itself, versioned for glibc and Go (+24 lines), and no vDSO for arm64. |
| `wasm: map a program's data without execute permission` | +7 | Defines `VMA_DATA_DEFAULT_FLAGS` as arm64 and x86 do: a program's bss, brk, and its stack if it has no `PT_GNU_STACK`, are not executable unless its personality has `READ_IMPLIES_EXEC`. | Linux's default makes them executable, where the programs' own architectures do not: `/proc/PID/maps` read `rwxp`, and code there ran without `mprotect(PROT_EXEC)`, which the host's translators check for. | Without it, data that the program can run. |
| `wasm: ptrace's own requests and registers of x86-64 tasks` | +88, −2 | An x86-64 tracer of an x86-64 task has `PTRACE_GETREGS`, `SETREGS`, `GETFPREGS`, `SETFPREGS`, `PEEKUSR` and `POKEUSR`, through the regsets that it had; a system call's `rax` is `-ENOSYS` from its entry, as on x86-64; a base of `fs` or `gs` beyond user space is refused. | gdb and other x86-64 tracers use these requests, which failed with `EIO`, and read `rax` at a call's entry stop, which held the call's number. | `PTRACE_GETREGSET` and `SETREGSET` only. |
| `wasm: clone's TLS, semctl, the vsyscall page and cpuinfo as x86-64's` | +63, −10 | For x86-64 tasks: `clone()` refuses a TLS base beyond user space with `EPERM`, `semctl()` writes x86-64's `struct semid64_ds`, a call of the vsyscall page with a bad pointer is a `SIGSEGV`, and `/proc/cpuinfo` has the `power management` line. | x86-64's `semid64_ds` has padding that the generic one has not, so `IPC_STAT` gave the wrong times and count; the rest is what x86-64 programs and their tests expect of Linux. | Linux's arm64 behaviour in each. |
| `wasm: log an unhandled user fault above TASK_SIZE` | +26, −7 | Logs an access at or above `TASK_SIZE` that nothing handles, which got its `SIGSEGV` without a line, and gives each such line the file and offset of the faulting instruction (`print_vma_addr()`), once `show_unhandled_signals` allows it and within its rate limit. Unkernel's, as [`0d29a89`](https://github.com/pithings/unkernel/commit/0d29a89574fb809c569d2d4bf8d95c73188a57be) changed its port. | A program that crashes on a pointer beyond user space said nothing in `dmesg`, and the line of the others named no file. | The kernel's log without the line. |
| `wasm: an x86-64 task's segfault line names its ip and sp` | +14, −1 | An x86-64 task's line has x86-64's form: `ip`, `sp` and the page fault's error code, from its own registers. | The line had the arm64 registers' `pc`, `sp` and `lr`, which for an x86-64 task hold the arguments of its last system call. | A line with numbers that mean nothing. |
| `wasm: expedite RCU's grace periods once the machine goes down` | +25 | A reboot notifier, the first of the chain, sets `rcu_expedited` as `/sys/kernel/rcu_expedited` does, before `device_shutdown()`. | `device_shutdown()` waits for grace periods: virtio's shutdown, the balloon's and its page reporting. With several CPUs a normal one lasts a few ticks of 10 ms, and a poweroff took 140 ms on two CPUs against 6 ms on one. | `rcupdate.rcu_expedited=1` in the command line, which expedites every grace period while the machine runs too. |

## What the series no longer has

The series had 33 patches when Roomette took over the port, and 25 before the round that made it 21; the virtio console made it 22, with less of the port, and virtio-mmio kept it at 22, with LLVM 23's fix; SVE made it 23 and AVX-512 24, and the vDSO kept it at 24, in place of the patch that versioned x86-64's stub; data without execute permission made it 25, and what x86-64 programs expect of ptrace, `semctl`, `clone`, the vsyscall page, `openat2` and `fdinfo` 28; unkernel's log of the faults that nothing handles, x86-64's line in it and the expedited grace periods of a poweroff made it 31. [The build's README](../../README.md#port-history) has the history; in short:

| Gone | In its place |
| --- | --- |
| The drivers `kwblk`, `kwnet`, `kwvsock`, `kwshm`, `kwinput`, `kwsnd`, and 9p with its `metatimeout` | The kernel's own virtio drivers: virtio-blk, virtio-net, virtio-vsock, virtio-fs, virtio-balloon. |
| The virtio transport `kwvirtio`, and the patch that let every CPU call it | The stock virtio-mmio driver, with the registers of the host's devices as two calls of the host. |
| The console driver `hvc_wasm`, with standard input, the console's interrupt and its window size | virtio-console, and a boot console on WASI's standard output until it is there. |
| `DUMMY_NUMDUMMIES`, `NF_CONNTRACK_HASHSIZE`, `NET_DEVMEM` | Boot parameters in the command line that the bundle carries. |
| `kernel: Allow arch-specific panic handling` | A panic notifier in the port. |
| `kthread: add park points`, `mm: add drop_caches()`, `random: reseed` | Nothing: they were for snapshots. |
| `erofs: work with a vmalloc that cannot map pages` | No compression in erofs (`EROFS_FS_ZIP` is off). A host keeps an image compressed and decompresses what the guest reads: package [`zdisk`](../../../../zdisk). |
| `wasm: export only what the host reads` | The list of exports in the build's [linker wrapper](../../llvm-wrapper.py), and a reference to `__start_init_stack` in the [CPU adapter](../../cpu.c), which the kernel's linker script needs defined. |

## What the port consists of

Everything here is in `arch/wasm` unless it says otherwise, after the patches above.

| Part | What it does | What for | What could take its place |
| --- | --- | --- | --- |
| The devices' registers (`asm/io.h`, `virtio.c`) | I/O memory from `WASM_MMIO_BASE` on as two calls of the host, and a platform device for each of the host's virtio-mmio devices. | Every device: the console, disks, the network, the balloon, sockets, shares. | Nothing: a WebAssembly memory has no addresses that trap. Device tree or ACPI would find the devices without `virtio.c`, and take more code than it. |
| The boot console (`setup.c`) | The kernel's messages through WASI's standard output from the first line on, until `hvc0` registers. | Seeing why a boot failed before the virtio console was there; a host without virtio-console. | Nothing: the messages wait in the kernel's log until a console prints them, and a panic's message reaches the host anyway. |
| WASI (`wasi.c`, `time.c`, `random.c`, `reboot.c`) | The clock, idling, the command line, the initramfs, the first random numbers, the end of the machine. | Starting at all. | Nothing: it is the interface that Wasm hosts have. |
| The guest CPU (`asm/kw_emu.h`, `x86_*.c`, `mm/tlb.c`, `mm/fault.c`, and [`cpu.c`](../../cpu.c) of the build) | Hands a program's code to the host's translators, and tells them what to forget. | Running any program. | Nothing: it is the design. |
| `irq.c` | A word of the interrupts that the host raised, which the kernel looks at: the timer and virtio. | Every device. | See `cond_resched()` above. |
| `smp.c`, `wait.c`, `kw_spin_us=` | Starts CPUs through the host; a CPU that waits spins 20 µs and then sleeps. | Several CPUs. | Nothing. |
| `process.c`, `/proc/kwmove` | The switch between tasks on the host's stacks, tasks that move to another CPU, and counts of both. | Every task. | Nothing. |
| `kw.isa=`, `kw.x86isa=` | A guest with fewer CPU features than the host has. | Tests, and programs that a feature breaks. | Nothing. |

## Changing a patch

The patches are commits of a Linux tree at `c75c928bb4af01748aa107d9fb254e7ac79c49a9`, exported with `git format-patch` without signature, statistics and index lines, and with a commit of zeros. Apply the series to that commit with `git am`, change or add commits, and export them again. Roomette's own patches have the author `Roomette contributors <build@roomette.invalid>`; the others keep theirs. [`verify.mjs`](../../verify.mjs) checks what the built kernel imports and exports.
